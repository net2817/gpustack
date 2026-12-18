// Package billing 实现模型计费与 Key 级额度（PRD v2.0 计费，对标 new-api 的
// 模型价格 + 用户额度 + OpenAI 兼容订阅/用量查询，按内部部署场景裁剪）。
//
// 计费模型（对齐 new-api 双模式）：
//   - ratio 模式（默认）：cost = (prompt_tokens × price_in + cached_tokens × price_cached
//   - completion_tokens × price_out) / 1M × multiplier
//     price_* 为 USD per 1M tokens；multiplier 模型倍率（分组/环境差异）
//   - 价格未配置的模型：不计费（cost=0）但记账——避免新模型上线漏配价格导致 429 误伤
//
// 额度：Key 级（映射 cloudgw.KeyConfig.Name），quota 单位 = 微美元（μ$）整数，
//
//	避免浮点累计误差；QuotaPerUSD = 1_000_000。 Unlimited=0（不限）。
//
// 扣费时机：网关 finish → meter.Record 之后 → Billing.Charge（同步，额度竞态可接受：
//
//	内网管理面量级，悲观锁成本高于误差容忍）。
//
// 查询：OpenAI 兼容 /v1/dashboard/billing/subscription 与 /usage（业务方可编程集成）。
package billing

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// QuotaPerUSD 1 美元 = 1,000,000 微美元（μ$）。
const QuotaPerUSD = 1_000_000

// ModelPrice 模型单价（USD / 1M tokens）。
type ModelPrice struct {
	Model       string  `json:"model"`        // 路由名或上游模型名（计费按路由名，业务视角）
	PriceIn     float64 `json:"price_in"`     // 输入 USD/1M
	PriceCached float64 `json:"price_cached"` // 缓存命中输入 USD/1M（0 = 按 PriceIn）
	PriceOut    float64 `json:"price_out"`    // 输出 USD/1M
	Multiplier  float64 `json:"multiplier"`   // 倍率（0 = 1.0）
}

// Store 计费存储（复用主 SQLite）。
type Store struct{ DB *sql.DB }

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	s := &Store{DB: db}
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS model_prices (
	model TEXT PRIMARY KEY,
	price_in REAL NOT NULL, price_cached REAL NOT NULL DEFAULT 0, price_out REAL NOT NULL,
	multiplier REAL NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS key_quota (
	name TEXT PRIMARY KEY,
	remain INTEGER NOT NULL DEFAULT 0,
	used INTEGER NOT NULL DEFAULT 0,
	unlimited INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);`)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// SetPrice 配置模型价格（upsert）。
func (s *Store) SetPrice(p ModelPrice) error {
	if p.Model == "" || p.PriceIn < 0 || p.PriceOut < 0 || p.PriceCached < 0 {
		return fmt.Errorf("model 与非负价格必填")
	}
	if p.Multiplier <= 0 {
		p.Multiplier = 1
	}
	_, err := s.DB.Exec(`INSERT INTO model_prices (model,price_in,price_cached,price_out,multiplier,updated_at)
		VALUES (?,?,?,?,?,?) ON CONFLICT(model) DO UPDATE SET
		price_in=excluded.price_in, price_cached=excluded.price_cached, price_out=excluded.price_out,
		multiplier=excluded.multiplier, updated_at=excluded.updated_at`,
		p.Model, p.PriceIn, p.PriceCached, p.PriceOut, p.Multiplier, now())
	return err
}

// GetPrice 查价格（未配置 → false）。
func (s *Store) GetPrice(model string) (*ModelPrice, bool, error) {
	p := &ModelPrice{}
	err := s.DB.QueryRow(`SELECT model,price_in,price_cached,price_out,multiplier FROM model_prices WHERE model=?`, model).
		Scan(&p.Model, &p.PriceIn, &p.PriceCached, &p.PriceOut, &p.Multiplier)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return p, true, nil
}

// ListPrices 价格表。
func (s *Store) ListPrices() ([]*ModelPrice, error) {
	rows, err := s.DB.Query(`SELECT model,price_in,price_cached,price_out,multiplier FROM model_prices ORDER BY model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ModelPrice{}
	for rows.Next() {
		p := &ModelPrice{}
		if err := rows.Scan(&p.Model, &p.PriceIn, &p.PriceCached, &p.PriceOut, &p.Multiplier); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeletePrice 删除价格（回退不计费）。
func (s *Store) DeletePrice(model string) error {
	res, err := s.DB.Exec(`DELETE FROM model_prices WHERE model=?`, model)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("模型 %s 无价格配置", model)
	}
	return nil
}

// Charge 计费扣费结果。
type Charge struct {
	CostUSD  float64 `json:"cost_usd"`
	CostMu   int64   `json:"cost_mu"` // 微美元
	RemainMu int64   `json:"remain_mu"`
	Exceeded bool    `json:"exceeded"` // 扣费后额度耗尽（下一请求将被拒）
	// F-I-01 KV/prefix 命中折扣明细（N2）：cached tokens 以 price_cached 计价的
	// 折扣额与折扣率——报表与对账可见「prefix 命中折扣」口径。
	CachedSavingsUSD float64 `json:"cached_savings_usd,omitempty"` // 折扣额（相对全按 PriceIn 计价的差额）
	CachedRatioPct   float64 `json:"cached_ratio_pct,omitempty"`   // 命中率 % = cached/prompt（0 输入时不带）
}

// SetQuota 设置 Key 额度（μ$；unlimited=true 忽略 remain）。prevRemain=-1 保留原值。
func (s *Store) SetQuota(name string, remainMu int64, unlimited bool) error {
	_, err := s.DB.Exec(`INSERT INTO key_quota (name,remain,used,unlimited,updated_at) VALUES (?,?,0,?,?)
		ON CONFLICT(name) DO UPDATE SET remain=excluded.remain, unlimited=excluded.unlimited, updated_at=excluded.updated_at`,
		name, remainMu, boolInt(unlimited), now())
	return err
}

// AddQuota 充值（正值充值，负值扣减；保留原值基础上增减）。
func (s *Store) AddQuota(name string, deltaMu int64) (int64, error) {
	if _, err := s.DB.Exec(`INSERT INTO key_quota (name,remain,used,unlimited,updated_at) VALUES (?,0,0,0,?)
		ON CONFLICT(name) DO NOTHING`, name, now()); err != nil {
		return 0, err
	}
	if _, err := s.DB.Exec(`UPDATE key_quota SET remain=remain+?, updated_at=? WHERE name=?`, deltaMu, now(), name); err != nil {
		return 0, err
	}
	var remain int64
	err := s.DB.QueryRow(`SELECT remain FROM key_quota WHERE name=?`, name).Scan(&remain)
	return remain, err
}

// KeyQuotaRow Key 额度行（列表返回）。
type KeyQuotaRow struct {
	Name      string `json:"name"`
	Remain    int64  `json:"remain"`
	Used      int64  `json:"used"`
	Unlimited bool   `json:"unlimited"`
}

// ListKeyQuotas 全部 Key 额度。
func (s *Store) ListKeyQuotas() ([]*KeyQuotaRow, error) {
	rows, err := s.DB.Query(`SELECT name,remain,used,unlimited FROM key_quota ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*KeyQuotaRow{}
	for rows.Next() {
		r := &KeyQuotaRow{}
		var un int
		if err := rows.Scan(&r.Name, &r.Remain, &r.Used, &un); err != nil {
			return nil, err
		}
		r.Unlimited = un == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetQuota 查额度（μ$）。不存在 → remain=0/unlimited=false（新 Key 无额度=不可计费调用？——
// 不，计费未启用时 KeyConfig 不查额度；只有 model_prices 有配置才走计费路径）。
func (s *Store) GetQuota(name string) (remain, used int64, unlimited bool, err error) {
	err = s.DB.QueryRow(`SELECT remain,used,unlimited FROM key_quota WHERE name=?`, name).
		Scan(&remain, &used, &unlimited)
	if err == sql.ErrNoRows {
		return 0, 0, false, nil
	}
	return
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// chargeArgs 计费入参（网关 finish 后传）。
type ChargeArgs struct {
	KeyName    string
	Model      string // 路由名
	Prompt     int64
	Cached     int64
	Completion int64
}

// ChargeArgsCost 只算不扣（FOCUS 报表/A-B 分析/insight 共用的成本口径；不动额度）。
func (s *Store) ChargeArgsCost(model string, prompt, cached, completion int64) (float64, error) {
	price, ok, err := s.GetPrice(model)
	if err != nil || !ok {
		return 0, err
	}
	pc := price.PriceCached
	if pc == 0 {
		pc = price.PriceIn
	}
	mul := price.Multiplier
	if mul <= 0 {
		mul = 1
	}
	nonCached := prompt - cached
	if nonCached < 0 {
		nonCached = 0
	}
	return (float64(nonCached)*price.PriceIn + float64(cached)*pc +
		float64(completion)*price.PriceOut) / 1_000_000 * mul, nil
}

// Charge 计费并扣额度。模型无价格配置 → cost 0 不扣额度（记 used=0 保持）。
// 额度耗尽（remain < cost 且非 unlimited）→ Exceeded=true（网关层拒后续请求）。
func (s *Store) Charge(args ChargeArgs) (*Charge, error) {
	price, ok, err := s.GetPrice(args.Model)
	if err != nil {
		return nil, err
	}
	costUSD := 0.0
	var savings struct {
		USD   float64
		ratio float64
	}
	if ok {
		pc := price.PriceCached
		if pc == 0 {
			pc = price.PriceIn // 缓存价未配置按输入价
		}
		mul := price.Multiplier
		if mul <= 0 {
			mul = 1
		}
		// F-I-01 口径修正（N2）：vLLM 的 prompt_tokens 是总量（含 cached）——
		// 非 cached 部分按 PriceIn、cached 部分按 price_cached（prefix 命中折扣）。
		// 旧公式 Prompt×PriceIn + Cached×PriceCached 把 cached 双算（多收费）。
		nonCached := args.Prompt - args.Cached
		if nonCached < 0 {
			nonCached = 0
		}
		costUSD = (float64(nonCached)*price.PriceIn +
			float64(args.Cached)*pc +
			float64(args.Completion)*price.PriceOut) / 1_000_000 * mul
		// 折扣明细：cached 部分若按 PriceIn 计价会贵多少
		if args.Cached > 0 && pc < price.PriceIn {
			savings.USD = (float64(args.Cached) * (price.PriceIn - pc)) / 1_000_000 * mul
			if args.Prompt > 0 {
				savings.ratio = float64(args.Cached) / float64(args.Prompt) * 100
			}
		}
	}
	costMu := int64(costUSD * QuotaPerUSD)

	remain, used, unlimited, err := s.GetQuota(args.KeyName)
	if err != nil {
		return nil, err
	}
	if unlimited {
		// 不限额度：只记 used
		if _, err := s.DB.Exec(`UPDATE key_quota SET used=used+?, updated_at=? WHERE name=?`, costMu, now(), args.KeyName); err != nil {
			return nil, err
		}
		return &Charge{CostUSD: costUSD, CostMu: costMu, RemainMu: -1,
			CachedSavingsUSD: savings.USD, CachedRatioPct: savings.ratio}, nil
	}
	// 无额度记录 = 该 Key 未启用计费（与 IsExceeded 口径一致）：
	// 不建行、不扣减（只回 cost 供日志/计量），否则首次请求后会凭空建出 remain=0 的行 → 后续全 429。
	var hasRow int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM key_quota WHERE name=?`, args.KeyName).Scan(&hasRow); err != nil {
		return nil, err
	}
	if hasRow == 0 {
		return &Charge{CostUSD: costUSD, CostMu: costMu, RemainMu: 0,
			CachedSavingsUSD: savings.USD, CachedRatioPct: savings.ratio}, nil
	}
	newRemain := remain - costMu
	newUsed := used + costMu
	if _, err := s.DB.Exec(`UPDATE key_quota SET remain=?, used=?, updated_at=? WHERE name=?`,
		newRemain, newUsed, now(), args.KeyName); err != nil {
		return nil, err
	}
	return &Charge{CostUSD: costUSD, CostMu: costMu, RemainMu: newRemain, Exceeded: newRemain <= 0 && costMu > 0,
		CachedSavingsUSD: savings.USD, CachedRatioPct: savings.ratio}, nil
}

// IsExceeded Key 是否已超额度（网关请求前检查；unlimited/无记录 → false）。
func (s *Store) IsExceeded(keyName string) (bool, error) {
	remain, _, unlimited, err := s.GetQuota(keyName)
	if err != nil {
		return false, err
	}
	if unlimited {
		return false, nil
	}
	// 无额度记录的 Key：未启用计费，放行
	if remain == 0 {
		rows, err := s.DB.Query(`SELECT 1 FROM key_quota WHERE name=? LIMIT 1`, keyName)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		if !rows.Next() {
			return false, nil // 无记录=未启用计费
		}
	}
	return remain <= 0, nil
}

// MarshalPrices JSON 导出（console 用）。
func MarshalPrices(ps []*ModelPrice) string {
	b, _ := json.MarshalIndent(ps, "", "  ")
	return strings.TrimSpace(string(b))
}

// ChargeSink cloudgw.BillingSink 兼容签名（平铺参数 → ChargeArgs）。
func (s *Store) ChargeSink(keyName, model string, prompt, cached, completion int64) (float64, int64, bool, error) {
	ch, err := s.Charge(ChargeArgs{KeyName: keyName, Model: model, Prompt: prompt, Cached: cached, Completion: completion})
	if err != nil {
		return 0, 0, false, err
	}
	return ch.CostUSD, ch.RemainMu, ch.Exceeded, nil
}

// SinkAdapter 实现 cloudgw.BillingSink 契约（避免 cloudgw→billing 直接依赖）。
type SinkAdapter struct {
	Store *Store
	// OrgExceededFn 组织月度预算闸门回调（orgusage.IsOrgExceeded 桥接；nil = 不启用）。
	// 依赖倒置：billing 不 import orgusage，server 装配时注入。
	OrgExceededFn func(org string) (bool, error)
}

// IsOrgExceeded 实现网关 OrgBudgetSink 接口。
func (a *SinkAdapter) IsOrgExceeded(org string) (bool, error) {
	if a.OrgExceededFn == nil || org == "" {
		return false, nil
	}
	return a.OrgExceededFn(org)
}

// Charge 平铺参数转 ChargeArgs 后计费。
func (a *SinkAdapter) Charge(keyName, model string, prompt, cached, completion int64) (float64, int64, bool, error) {
	return a.Store.ChargeSink(keyName, model, prompt, cached, completion)
}

// IsExceeded 超额判定。
func (a *SinkAdapter) IsExceeded(keyName string) (bool, error) {
	return a.Store.IsExceeded(keyName)
}
