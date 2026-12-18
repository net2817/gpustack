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
	// 缓存价：cached 用 price_cached（0=按 in）
	_ = s.SetPrice(ModelPrice{Model: "mc", PriceIn: 1.0, PriceCached: 0.25, PriceOut: 2.0})
	ch2, _ := s.Charge(ChargeArgs{KeyName: "k1", Model: "mc", Prompt: 1_000_000, Cached: 500_000, Completion: 1_000_000})
	// 1.0 + 0.25*0.5 + 2.0 = 3.125 USD
	if ch2.CostUSD < 3.12 || ch2.CostUSD > 3.13 {
		t.Errorf("缓存计费 cost=%v", ch2.CostUSD)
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
