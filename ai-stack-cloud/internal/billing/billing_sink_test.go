package billing

// billing_sink_test.go：billing.Store 满足 cloudgw.BillingSink 契约（编译期+行为）。

import "testing"

// 编译期契约校验（cloudgw.BillingSink 接口的方法集）
// 注：直接引 cloudgw 会成环，这里用同签名接口验证。

type sinkLike interface {
	Charge(keyName, model string, prompt, cached, completion int64) (costUSD float64, remainMu int64, exceeded bool, err error)
	IsExceeded(keyName string) (bool, error)
}

func TestStoreSatisfiesSinkShape(t *testing.T) {
	s := newStore(t)
	// SinkAdapter 实现 cloudgw.BillingSink 同签名
	var _ sinkLike = &SinkAdapter{Store: s}
}

func TestChargeSignature(t *testing.T) {
	s := newStore(t)
	_ = s.SetPrice(ModelPrice{Model: "m", PriceIn: 1.0, PriceOut: 2.0})
	_ = s.SetQuota("kk", 3_000_000, false)
	cost, remain, exceeded, err := s.ChargeSink("kk", "m", 500_000, 0, 500_000)
	if err != nil {
		t.Fatal(err)
	}
	if cost != 1.5 || remain != 1_500_000 || exceeded {
		t.Errorf("cost=%v remain=%v exceeded=%v", cost, remain, exceeded)
	}
}
