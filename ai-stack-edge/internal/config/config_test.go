package config

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// 缺少 tenant.id 必须拒绝——租户标识只能由云端签发
func TestLoadIdentity_RejectsEmptyTenant(t *testing.T) {
	p := write(t, "identity.yaml", "tenant:\n  name: x\n")
	_, err := LoadIdentity(p)
	if err == nil {
		t.Fatal("缺少 tenant.id 应报错")
	}
}

// 代理形态缺代理地址应报错
func TestNetwork_ProxyWithoutURL(t *testing.T) {
	n := &Network{Mode: NetworkProxy}
	if err := n.Validate(); err == nil {
		t.Error("proxy 形态缺地址应报错")
	}
}

// 中转形态缺 URL 应报错
func TestNetwork_RelayWithoutURL(t *testing.T) {
	n := &Network{Mode: NetworkRelay}
	if err := n.Validate(); err == nil {
		t.Error("relay 形态缺 url 应报错")
	}
}

// 非法形态值应报错
func TestNetwork_InvalidMode(t *testing.T) {
	n := &Network{Mode: "whatever"}
	if err := n.Validate(); err == nil {
		t.Error("非法 mode 应报错")
	}
}

// 四种合法形态都应通过
func TestNetwork_ValidModes(t *testing.T) {
	cases := []*Network{
		{Mode: NetworkDirect},
		{Mode: NetworkIsolated},
		{Mode: NetworkProxy, Proxy: ProxyConfig{HTTP: "http://p:3128"}},
		{Mode: NetworkRelay, Relay: RelayConfig{URL: "http://r:8443"}},
	}
	for i, n := range cases {
		if err := n.Validate(); err != nil {
			t.Errorf("case %d (%s) 不应报错: %v", i, n.Mode, err)
		}
	}
}

// 云端地址必须配置
func TestLoadCloud_RequiresEndpoint(t *testing.T) {
	p := write(t, "cloud.yaml", "cloud:\n  timeout: 5s\n")
	if _, err := LoadCloud(p); err == nil {
		t.Error("缺少 endpoint 应报错")
	}
}

// 正常解析
func TestLoadCloud_OK(t *testing.T) {
	p := write(t, "cloud.yaml", "cloud:\n  endpoint: https://a.example.com\n  timeout: 5s\n")
	c, err := LoadCloud(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Endpoint != "https://a.example.com" {
		t.Errorf("endpoint = %q", c.Endpoint)
	}
	if c.Timeout.Seconds() != 5 {
		t.Errorf("timeout = %v", c.Timeout)
	}
}

// 卡型表缺失时应返回内置表，不阻断启动
func TestLoadProfiles_MissingFileFallsBack(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nope.yaml")
	profs, err := LoadProfiles(p)
	if err != nil {
		t.Fatalf("文件缺失不应报错: %v", err)
	}
	if len(profs.Profiles) == 0 {
		t.Error("应返回内置卡型表")
	}
}
