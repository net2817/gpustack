package billing

// billing_test.go：价格配置 / 计费公式 / 扣额度 / 超额判定 / 充值。

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPriceCRUD(t *testing.T) {
	s := newStore(t)
	if err := s.SetPrice(ModelPrice{Model: "qwen2.5-0.5b-instruct", PriceIn: 0.5, PriceCached: 0.1, PriceOut: 1.0, Multiplier: 2}); err != nil {
		t.Fatal(err)
	}
	p, ok, _ := s.GetPrice("qwen2.5-0.5b-instruct")
	if !ok || p.PriceIn != 0.5 || p.Multiplier != 2 {
		t.Errorf("price 不符: %+v", p)
	}
	// upsert 覆盖
	_ = s.SetPrice(ModelPrice{Model: "qwen2.5-0.5b-instruct", PriceIn: 0.8, PriceOut: 1.6})
	p2, _, _ := s.GetPrice("qwen2.5-0.5b-instruct")
	if p2.PriceIn != 0.8 {
		t.Errorf("覆盖失败: %+v", p2)
	}
	// 列表/删除
	list, _ := s.ListPrices()
	if len(list) != 1 {
		t.Fatalf("list=%d", len(list))
	}
	if err := s.DeletePrice("qwen2.5-0.5b-instruct"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.GetPrice("qwen2.5-0.5b-instruct"); ok {
		t.Error("删除后应无")
	}
	if err := s.DeletePrice("nope"); err == nil {
		t.Error("删除不存在应报错")
	}
	// 负价格拒绝
	if err := s.SetPrice(ModelPrice{Model: "bad", PriceIn: -1}); err == nil {
		t.Error("负价格应拒绝")
	}
}

func TestChargeFormula(t *testing.T) {
	s := newStore(t)
	// 1M in=$0.5, out=$1.0, mul=1：1000 in + 500 out = $0.5*0.001+$1.0*0.0005=$0.001
	_ = s.SetPrice(ModelPrice{Model: "m", PriceIn: 0.5, PriceOut: 1.0})
	ch, err := s.Charge(ChargeArgs{KeyName: "k1", Model: "m", Prompt: 1000, Completion: 500})
	if err != nil {
		t.Fatal(err)
	}
	if ch.CostUSD < 0.00099 || ch.CostUSD > 0.00101 {
		t.Errorf("cost=%v", ch.CostUSD)
	}
	// 缓存价（F-I-01 口径修正后）：prompt=总量含 cached——
	// nonCached=0.5M×1.0 + cached=0.5M×0.25 + out=1M×2.0 = 0.5+0.125+2.0 = 2.625 USD
	// （旧公式把 cached 双算成 1.0+0.125+2.0=3.125——多收 $0.5）
	// 折扣 = cached×(PriceIn-PriceCached)/1M = 0.5M×0.75 = $0.375
	_ = s.SetPrice(ModelPrice{Model: "mc", PriceIn: 1.0, PriceCached: 0.25, PriceOut: 2.0})
	ch2, _ := s.Charge(ChargeArgs{KeyName: "k1", Model: "mc", Prompt: 1_000_000, Cached: 500_000, Completion: 1_000_000})
	if ch2.CostUSD < 2.62 || ch2.CostUSD > 2.63 {
		t.Errorf("缓存计费 cost=%v（应为 2.625：prompt 总量口径，cached 不双算）", ch2.CostUSD)
	}
	if ch2.CachedSavingsUSD < 0.374 || ch2.CachedSavingsUSD > 0.376 {
		t.Errorf("折扣明细=%v（应为 0.375：cached×(in-cached)/1M）", ch2.CachedSavingsUSD)
	}
	if ch2.CachedRatioPct < 49.9 || ch2.CachedRatioPct > 50.1 {
		t.Errorf("命中率=%v（应为 50%%）", ch2.CachedRatioPct)
	}
}

func TestQuotaAndExceeded(t *testing.T) {
	s := newStore(t)
	_ = s.SetPrice(ModelPrice{Model: "m", PriceIn: 1.0, PriceOut: 1.0})
	// 额度 $2（2_000_000 μ$）：请求 1M+1M=2 USD → 扣完 remain=0 → Exceeded
	_ = s.SetQuota("k-low", 2_000_000, false)
	ch, _ := s.Charge(ChargeArgs{KeyName: "k-low", Model: "m", Prompt: 500_000, Completion: 500_000})
	if ch.Exceeded {
		t.Errorf("第一次扣 $1 不应超: %+v", ch)
	}
	ch2, _ := s.Charge(ChargeArgs{KeyName: "k-low", Model: "m", Prompt: 500_000, Completion: 500_000})
	if !ch2.Exceeded {
		t.Errorf("扣完应 Exceeded: %+v", ch2)
	}
	ex, _ := s.IsExceeded("k-low")
	if !ex {
		t.Error("IsExceeded 应 true")
	}
	// 充值后恢复
	remain, _ := s.AddQuota("k-low", 1_000_000)
	if remain != 1_000_000 {
		t.Errorf("充值后 remain=%d", remain)
	}
	if ex, _ := s.IsExceeded("k-low"); ex {
		t.Error("充值后不应超")
	}
	// unlimited
	_ = s.SetQuota("k-un", 0, true)
	chU, _ := s.Charge(ChargeArgs{KeyName: "k-un", Model: "m", Prompt: 10_000_000, Completion: 0})
	if chU.Exceeded || chU.RemainMu != -1 {
		t.Errorf("unlimited 不应超: %+v", chU)
	}
	// 未启用计费的 key（无记录）不判超
	if ex, _ := s.IsExceeded("k-new"); ex {
		t.Error("无记录 key 不应判超")
	}
	// used 累计验证
	_, used, _, _ := s.GetQuota("k-low")
	if used <= 0 {
		t.Errorf("used 应累计: %d", used)
	}
}

func TestChargeNoPrice(t *testing.T) {
	s := newStore(t)
	// 无价格模型：cost 0，不扣额度不报错（新模型上线漏配保护）
	ch, err := s.Charge(ChargeArgs{KeyName: "k", Model: "unpriced", Prompt: 1000, Completion: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if ch.CostUSD != 0 || ch.CostMu != 0 {
		t.Errorf("无价格应 cost=0: %+v", ch)
	}
}

// 无额度记录的 Key（未启用计费）：Charge 不建行、不扣减；连续请求不会变成「额度已耗尽」。
func TestChargeNoQuotaRowKeepsBillingOff(t *testing.T) {
	s := newStore(t)
	_ = s.SetPrice(ModelPrice{Model: "m", PriceIn: 1.0, PriceOut: 1.0})
	ch, err := s.Charge(ChargeArgs{KeyName: "k-norow", Model: "m", Prompt: 1_000_000, Completion: 0})
	if err != nil {
		t.Fatal(err)
	}
	if ch.CostUSD <= 0 || ch.Exceeded {
		t.Errorf("无记录 Key 应计成本但不判超: %+v", ch)
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM key_quota WHERE name='k-norow'`).Scan(&n)
	if n != 0 {
		t.Errorf("无记录 Key 的 Charge 不应建 key_quota 行，得到 %d", n)
	}
	if ex, _ := s.IsExceeded("k-norow"); ex {
		t.Error("连续请求后仍不应判超（未启用计费）")
	}
	// 有记录的 Key 仍正常扣减
	_ = s.SetQuota("k-row", 1_000_000, false)
	ch2, _ := s.Charge(ChargeArgs{KeyName: "k-row", Model: "m", Prompt: 1_000_000, Completion: 0})
	if !ch2.Exceeded {
		t.Errorf("有记录 Key 扣完应 Exceeded: %+v", ch2)
	}
}

// ---- F-I-01 KV/prefix 命中折扣明细（N2，P0）：计费出折扣额与命中率 ----

// cached tokens 按 price_cached 计价：折扣额 = cached×(PriceIn-PriceCached)/1M×mul；
// 命中率 = cached/prompt×100。
func TestChargeCachedSavingsDetail(t *testing.T) {
	s := newStore(t)
	if err := s.SetPrice(ModelPrice{Model: "kv-route", PriceIn: 1.0, PriceCached: 0.25, PriceOut: 2.0, Multiplier: 1}); err != nil {
		t.Fatal(err)
	}
	// 100 prompt（总量）其中 40 cached + 10 out：
	// nonCached=60×1/1M + cached=40×0.25/1M + out=10×2/1M = 60+10+20 = 90e-6 = $0.00009
	// 折扣 = 40×(1-0.25)/1M = 30e-6 = $0.00003（相对全按 PriceIn 的 120e-6 差额）
	// 命中率 = 40/100 = 40%
	c, err := s.Charge(ChargeArgs{KeyName: "kv-key", Model: "kv-route", Prompt: 100, Cached: 40, Completion: 10})
	if err != nil {
		t.Fatal(err)
	}
	if c.CostUSD < 0.0000899 || c.CostUSD > 0.0000901 {
		t.Fatalf("cost 应 0.00009: %v", c.CostUSD)
	}
	if c.CachedSavingsUSD < 0.0000299 || c.CachedSavingsUSD > 0.0000301 {
		t.Fatalf("折扣额应 0.00003: %v", c.CachedSavingsUSD)
	}
	if c.CachedRatioPct < 39.9 || c.CachedRatioPct > 40.1 {
		t.Fatalf("命中率应 40%%: %v", c.CachedRatioPct)
	}
}

// 无缓存命中请求不带折扣明细（omitempty）。
func TestChargeNoCacheNoDetail(t *testing.T) {
	s := newStore(t)
	if err := s.SetPrice(ModelPrice{Model: "kv-route2", PriceIn: 1.0, PriceOut: 2.0}); err != nil {
		t.Fatal(err)
	}
	c, err := s.Charge(ChargeArgs{KeyName: "kv-key2", Model: "kv-route2", Prompt: 100, Cached: 0, Completion: 10})
	if err != nil {
		t.Fatal(err)
	}
	if c.CachedSavingsUSD != 0 || c.CachedRatioPct != 0 {
		t.Fatalf("无缓存不应有折扣明细: %+v", c)
	}
}
