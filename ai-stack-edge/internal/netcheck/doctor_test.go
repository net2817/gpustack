package netcheck

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack/internal/config"
)

// newCloud 构造指向 httptest 服务器的 cloud 配置。
func newCloud(srv *httptest.Server) *config.Cloud {
	return &config.Cloud{
		Endpoint: srv.URL,
		Timeout:  3 * time.Second,
	}
}

func TestDoctor_Direct_AllPass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()

	d := New(&config.Network{Mode: config.NetworkDirect}, newCloud(srv))
	d.HostChecks = false
	rep := d.Run(context.Background())
	if !rep.Passed {
		for _, c := range rep.Checks {
			t.Errorf("%s 未通过: %s", c.Name, c.Detail)
		}
	}
	if len(rep.Checks) < 2 {
		t.Fatalf("直连形态应至少有 DNS/TCP/HTTP 检查，得到 %d 项", len(rep.Checks))
	}
	// 服务器是 127.0.0.1 → DNS 跳过；TLS 不检查（http）
	names := checkNames(rep)
	for _, want := range []string{"TCP 连接", "API 健康检查"} {
		if !contains(names, want) {
			t.Errorf("缺少检查项 %s，实际: %v", want, names)
		}
	}
}

func TestDoctor_Direct_HTTPRefused(t *testing.T) {
	// 关闭的服务器 → TCP 拒绝
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	d := New(&config.Network{Mode: config.NetworkDirect},
		&config.Cloud{Endpoint: url, Timeout: time.Second})
	rep := d.Run(context.Background())
	if rep.Passed {
		t.Fatal("连接拒绝时诊断应失败")
	}
	if !hasFix(rep) {
		t.Error("失败项必须带修复命令，不能只有错误码")
	}
}

func TestDoctor_HTTP5xx_Fails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer srv.Close()

	d := New(&config.Network{Mode: config.NetworkDirect}, newCloud(srv))
	d.HostChecks = false
	rep := d.Run(context.Background())
	if rep.Passed {
		t.Fatal("云端 5xx 时诊断应失败")
	}
	for _, c := range rep.Checks {
		if c.Name == "API 健康检查" && c.Passed {
			t.Error("HTTP 503 不应视为健康")
		}
	}
}

func TestDoctor_Proxy_OnlyProxyPath(t *testing.T) {
	var directHits, proxyHits int
	// 直连目标：如果被直接请求说明 doctor 违反了"代理形态不做直连测试"
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits++
	}))
	defer direct.Close()
	// 伪装代理：任何经代理的请求都回 200
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
	}))
	defer proxy.Close()

	net := &config.Network{
		Mode: config.NetworkProxy,
		Proxy: config.ProxyConfig{
			HTTP:    proxy.URL,
			HTTPS:   proxy.URL,
			NoProxy: "localhost,127.0.0.1",
		},
	}
	d := New(net, newCloud(direct))
	d.HostChecks = false
	rep := d.Run(context.Background())

	if !rep.Passed {
		for _, c := range rep.Checks {
			t.Errorf("%s 未通过: %s（fix=%s）", c.Name, c.Detail, c.Fix)
		}
	}
	if directHits != 0 {
		t.Errorf("代理形态出现了 %d 次直连请求——违反按代理路径验证原则", directHits)
	}
	if proxyHits == 0 {
		t.Error("代理形态应经代理发起请求")
	}
	names := checkNames(rep)
	if !contains(names, "经代理连通") {
		t.Errorf("缺少「经代理连通」检查项: %v", names)
	}
	if contains(names, "DNS 解析") {
		t.Error("代理形态不应做 DNS 直连检查")
	}
}

func TestDoctor_Proxy_MissingConfig(t *testing.T) {
	// mode=proxy 但未配代理地址 → 代理配置项失败且给出修复命令
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer direct.Close()

	net := &config.Network{Mode: config.NetworkProxy}
	d := New(net, newCloud(direct))
	d.HostChecks = false
	rep := d.Run(context.Background())
	if rep.Passed {
		t.Fatal("无代理地址时诊断应失败")
	}
	if !hasFix(rep) {
		t.Error("失败项必须带修复命令")
	}
}

func TestDoctor_Relay_TokenMissing(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer relay.Close()

	net := &config.Network{
		Mode:  config.NetworkRelay,
		Relay: config.RelayConfig{URL: relay.URL, TokenFile: "/nonexistent/token"},
	}
	d := New(net, newCloud(relay))
	d.HostChecks = false
	rep := d.Run(context.Background())
	if rep.Passed {
		t.Fatal("token 缺失时诊断应失败")
	}
	found := false
	for _, c := range rep.Checks {
		if c.Name == "中转凭证" && !c.Passed {
			found = true
			if !strings.Contains(c.Fix, "token") {
				t.Errorf("修复提示应提到 token 文件: %s", c.Fix)
			}
		}
	}
	if !found {
		t.Error("缺少「中转凭证」失败项")
	}
}

func TestDoctor_Relay_OK(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer relay.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	net := &config.Network{
		Mode:  config.NetworkRelay,
		Relay: config.RelayConfig{URL: relay.URL, TokenFile: token},
	}
	d := New(net, newCloud(relay))
	d.HostChecks = false
	rep := d.Run(context.Background())
	if !rep.Passed {
		for _, c := range rep.Checks {
			t.Errorf("%s 未通过: %s", c.Name, c.Detail)
		}
	}
}

func TestDoctor_Isolated_SkipsOutbound(t *testing.T) {
	d := New(&config.Network{Mode: config.NetworkIsolated},
		&config.Cloud{Endpoint: "https://cloud.example.internal", Timeout: time.Second})
	d.HostChecks = false // 本用例只验证网络形态路由，主机检查另有用例
	rep := d.Run(context.Background())
	if !rep.Passed {
		t.Fatal("隔离形态（时间正常）应诊断通过")
	}
	for _, c := range rep.Checks {
		if c.Name == "TCP 连接" || c.Name == "DNS 解析" {
			t.Errorf("隔离形态不应有出站检查项: %s", c.Name)
		}
	}
}

func TestFormatHuman_ContainsFixAndVerdict(t *testing.T) {
	rep := &Report{
		Mode: config.NetworkProxy,
		Checks: []Check{
			{Name: "代理配置", Passed: true, Detail: "http=…"},
			{Name: "经代理连通", Passed: false, Detail: "请求失败", Fix: "确认代理白名单"},
		},
	}
	out := rep.FormatHuman()
	if !strings.Contains(out, "✗ 经代理连通") {
		t.Errorf("失败项应有 ✗ 标记: %s", out)
	}
	if !strings.Contains(out, "确认代理白名单") {
		t.Errorf("修复命令应缩进输出: %s", out)
	}
	if !strings.Contains(out, "诊断未通过") {
		t.Error("应有未通过结论")
	}

	rep.Passed = true
	if out := rep.FormatHuman(); !strings.Contains(out, "诊断通过") {
		t.Error("通过时应有通过结论")
	}
}

func TestFormatHuman_JSONFields(t *testing.T) {
	// Check 的 json tag 齐全，--json 输出可直接被脚本解析（PRD F-E05 要求）
	c := Check{Name: "TCP 连接", Passed: true, Detail: "ok", Fix: ""}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"name"`, `"passed"`, `"detail"`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("JSON 输出缺少 %s: %s", key, b)
		}
	}
}

// ---------- 工具 ----------

func checkNames(r *Report) []string {
	var names []string
	for _, c := range r.Checks {
		names = append(names, c.Name)
	}
	return names
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func hasFix(r *Report) bool {
	for _, c := range r.Checks {
		if !c.Passed && c.Fix == "" {
			return false
		}
	}
	return true
}
