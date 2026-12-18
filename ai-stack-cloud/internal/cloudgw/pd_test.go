package cloudgw

import (
	"net/http"
	"testing"
)

// pd_test.go：F-I-03 P/D 分离（Target.Role + X-PIME-Role 池过滤）。

func mustGW(targets []Target) *Gateway {
	g, err := New(&Config{Routes: map[string][]Target{"r": targets}}, nil)
	if err != nil {
		panic(err)
	}
	return g
}

// 角色池过滤：prefill 请求只选 prefill target；decode 同理。
func TestPickTargetRole(t *testing.T) {
	g := mustGW([]Target{
		{Model: "m-pre", Weight: 100, URL: "http://pre:1", Role: "prefill"},
		{Model: "m-dec", Weight: 100, URL: "http://dec:1", Role: "decode"},
	})
	// prefill 请求 200 次全落 prefill 池
	for i := 0; i < 200; i++ {
		tg, err := g.pickTargetRole("r", "prefill")
		if err != nil || tg.Model != "m-pre" {
			t.Fatalf("prefill 应全落 prefill 池: %+v %v", tg, err)
		}
	}
	// decode 同理
	tg, err := g.pickTargetRole("r", "decode")
	if err != nil || tg.Model != "m-dec" {
		t.Fatalf("decode 应落 decode 池: %+v %v", tg, err)
	}
	// 无角色请求只用默认池——本路由全是带 Role 的 target → 无可用
	if _, err := g.pickTargetRole("r", ""); err == nil {
		t.Fatal("全 Role 路由对默认请求应无可用")
	}
}

// 池空回落：decode 池未部署时 decode 请求回落默认 target（服务连续性）。
func TestRoleFallback(t *testing.T) {
	g := mustGW([]Target{
		{Model: "m-base", Weight: 100, URL: "http://base:1"}, // 默认池
		{Model: "m-pre", Weight: 100, URL: "http://pre:1", Role: "prefill"},
	})
	tg, err := g.pickTargetRole("r", "decode")
	if err != nil || tg.Model != "m-base" {
		t.Fatalf("decode 池空应回落默认: %+v %v", tg, err)
	}
	tg2, err := g.pickTargetRole("r", "prefill")
	if err != nil || tg2.Model != "m-pre" {
		t.Fatalf("prefill 应落 prefill: %+v %v", tg2, err)
	}
}

// pdRole 头解析：非法值/空按默认。
func TestPDRole(t *testing.T) {
	r, _ := http.NewRequest("POST", "/", nil)
	if pdRole(r) != "" {
		t.Fatal("无头应空")
	}
	r.Header.Set("X-PIME-Role", "Prefill")
	if pdRole(r) != "prefill" {
		t.Fatal("大小写归一")
	}
	r.Header.Set("X-PIME-Role", "bogus")
	if pdRole(r) != "" {
		t.Fatal("非法值按空（角色是优化非契约）")
	}
}
