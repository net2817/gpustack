package relay

import (
	cryptorand "crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// 自签 CA + 用它签发 TLS 服务器的证书（NewWithCA 真机缺口回归用）。
func makeTestCA(t *testing.T) (caPEM []byte, srv *httptest.Server) {
	t.Helper()
	key, err := rsa.GenerateKey(cryptorand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "relay-test-ca"},
		NotBefore:    time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, &tpl, &tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	srvKey, err := rsa.GenerateKey(cryptorand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srvTpl := x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDer, err := x509.CreateCertificate(cryptorand.Reader, &srvTpl, caCert, &srvKey.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	srvTLS := &tls.Certificate{Certificate: [][]byte{srvDer}, PrivateKey: srvKey}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"cloud":"ok"}`))
	})
	srv = httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{*srvTLS}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return caPEM, srv
}

// NewWithCA：云端 HTTPS 自签场景，relay 必须带 CA 才能反代/healthz（212 真机缺口回归）。
func TestNewWithCA_ProxyAndHealth(t *testing.T) {
	caPEM, cloud := makeTestCA(t)

	dbPath := filepath.Join(t.TempDir(), "relay-ca.db")
	s, err := NewWithCA(cloud.URL, "", dbPath, caPEM)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	rs := httptest.NewServer(s.Handler())
	t.Cleanup(rs.Close)

	// healthz 应 ok（无 CA 时这里会 degraded）
	resp, err := http.Get(rs.URL + "/relay/healthz")
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		CloudReachable bool `json:"cloud_reachable"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if !out.CloudReachable {
		t.Error("带 CA 时 healthz 应可达（cloud_reachable=true）")
	}

	// 反代透传应 200
	resp2, err := http.Get(rs.URL + "/pime/agent/heartbeat")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Errorf("带 CA 反代应 200，得到 %d", resp2.StatusCode)
	}

	// 错 CA（空）应解析失败
	if _, err := NewWithCA(cloud.URL, "", filepath.Join(t.TempDir(), "x.db"), []byte("not-pem")); err == nil {
		t.Error("非法 PEM 应报错")
	}
}

func newRelay(t *testing.T, token string) (*Server, *httptest.Server, *httptest.Server) {
	t.Helper()
	// 假云端：心跳/用量/trace 全收
	cloudHits := map[string]int{}
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"cloud":"ok","path":"` + r.URL.Path + `"}`))
	}))
	t.Cleanup(cloud.Close)

	dbPath := filepath.Join(t.TempDir(), "relay.db")
	s, err := New(cloud.URL, token, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	rs := httptest.NewServer(s.Handler())
	t.Cleanup(rs.Close)
	_ = cloudHits
	return s, rs, cloud
}

func TestProxy_HeartbeatThrough(t *testing.T) {
	_, rs, _ := newRelay(t, "")
	req, _ := http.NewRequest("POST", rs.URL+"/pime/agent/heartbeat",
		strings.NewReader(`{"id":"edge-1","hostname":"h","gpus":[]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("透传应 200，得到 %d", resp.StatusCode)
	}
}

func TestProxy_UsageBatch(t *testing.T) {
	_, rs, _ := newRelay(t, "")
	req, _ := http.NewRequest("POST", rs.URL+"/pime/api/v1/usage/batch",
		strings.NewReader(`{"tenant_id":"hospital-A","events":[]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("用量透传应 200，得到 %d", resp.StatusCode)
	}
}

func TestToken(t *testing.T) {
	_, rs, _ := newRelay(t, "secret-token")
	// 无 token → 401
	resp, _ := http.Get(rs.URL + "/pime/agent/heartbeat")
	if resp.StatusCode != 401 {
		t.Errorf("无 token 应 401，得到 %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	// 错 token → 401
	req, _ := http.NewRequest("POST", rs.URL+"/pime/agent/heartbeat", strings.NewReader(`{}`))
	req.Header.Set("X-Relay-Token", "wrong")
	resp2, _ := http.DefaultClient.Do(req)
	if resp2.StatusCode != 401 {
		t.Errorf("错 token 应 401，得到 %d", resp2.StatusCode)
	}
	_ = resp2.Body.Close()
	// 正确 token → 透传
	req3, _ := http.NewRequest("POST", rs.URL+"/pime/agent/heartbeat", strings.NewReader(`{}`))
	req3.Header.Set("X-Relay-Token", "secret-token")
	resp3, _ := http.DefaultClient.Do(req3)
	if resp3.StatusCode != 200 {
		t.Errorf("正确 token 应 200，得到 %d", resp3.StatusCode)
	}
	_ = resp3.Body.Close()
}

func TestHealth(t *testing.T) {
	_, rs, _ := newRelay(t, "")
	resp, err := http.Get(rs.URL + "/relay/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("健康检查应 200（假云端可达），得到 %d", resp.StatusCode)
	}
	var out struct {
		Status         string `json:"status"`
		CloudReachable bool   `json:"cloud_reachable"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.CloudReachable || out.Status != "ok" {
		t.Errorf("云端可达性错误: %+v", out)
	}
}

func TestCacheLog_HotModels(t *testing.T) {
	s, rs, _ := newRelay(t, "")
	post := func(model string) {
		req, _ := http.NewRequest("POST", rs.URL+"/relay/cache-log",
			strings.NewReader(fmt.Sprintf(`{"model":%q,"client":"edge-1"}`, model)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("登记应 200: %s → %d", model, resp.StatusCode)
		}
	}
	post("qwen2.5-0.5b-instruct")
	post("qwen2.5-0.5b-instruct")
	post("qwen3-4b")
	hot, err := s.HotModels(24)
	if err != nil {
		t.Fatal(err)
	}
	if len(hot) != 2 {
		t.Fatalf("应 2 个去重模型，得到 %d", len(hot))
	}
	if hot[0].Model != "qwen2.5-0.5b-instruct" || hot[0].Hits != 2 {
		t.Errorf("热门排序错误: %+v", hot[0])
	}
}

func TestCacheLog_TokenRequired(t *testing.T) {
	_, rs, _ := newRelay(t, "tok")
	resp, _ := http.Post(rs.URL+"/relay/cache-log", "application/json",
		strings.NewReader(`{"model":"m"}`))
	if resp.StatusCode != 401 {
		t.Errorf("cache-log 无 token 应 401，得到 %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

func TestCloudDown_Degraded(t *testing.T) {
	// 云端不可达：healthz 503 degraded；代理透传 502
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	cloudURL := dead.URL
	dead.Close() // 立即关闭 = 不可达
	s, err := New(cloudURL, "", filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	rs := httptest.NewServer(s.Handler())
	t.Cleanup(rs.Close)

	resp, err := http.Get(rs.URL + "/relay/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 503 {
		t.Errorf("云端不可达应 503 degraded，得到 %d", resp.StatusCode)
	}
}

// ---- 原测试用的 io import ----
var _ = fmt.Sprintf
