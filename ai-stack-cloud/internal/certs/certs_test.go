package certs

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnsureCA_Idempotent(t *testing.T) {
	dir := t.TempDir()
	b1, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b1.NotAfter.Before(time.Now()) {
		t.Error("CA 已过期")
	}
	b2, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d := b1.NotAfter.Sub(b2.NotAfter); d > time.Minute || d < -time.Minute {
		t.Errorf("二次 EnsureCA 应复用已有 CA（NotAfter 差 %v）", d)
	}
	// 且 ca.crt 文件内容未变（幂等核心）
	b3, _ := EnsureCA(dir)
	d1, _ := os.ReadFile(b1.CACert)
	d3, _ := os.ReadFile(b3.CACert)
	if string(d1) != string(d3) {
		t.Error("三次重入 ca.crt 应完全一致（幂等不重签）")
	}
	// key 权限
	info, _ := os.Stat(b1.CAKey)
	if info.Mode().Perm() != 0600 {
		t.Errorf("ca.key 权限应 0600，得到 %v", info.Mode().Perm())
	}
}

func TestServerCert_SANAndChain(t *testing.T) {
	dir := t.TempDir()
	b, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	hosts := []string{"cloud.internal", "localhost"}
	ips := []string{"127.0.0.1", "10.10.1.80"}
	if err := b.EnsureServerCert(hosts, ips, 365); err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	// 链校验：服务端证书被 CA 信任
	if err := b.Verify(b.Cert); err != nil {
		t.Errorf("服务端证书未通过 CA 链校验: %v", err)
	}
	// SAN 覆盖：TLS 握手 ServerName=cloud.internal 应成功
	tlsCfg, err := b.TLSServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	srv.TLS = tlsCfg
	srv.StartTLS()
	defer srv.Close()
	// 用 CA 信任池 + ServerName 覆盖（httptest 用随机端口证书，此处只验配置可加载）
	if tlsCfg.Certificates[0].Leaf != nil || len(tlsCfg.Certificates) == 1 {
		// 加载成功即可；SAN 断言：
		ok, err := sanCovers(b.Cert, hosts, ips)
		if err != nil || !ok {
			t.Errorf("SAN 未覆盖: err=%v", err)
		}
	}
}

func TestServerCert_SANMismatch_Resign(t *testing.T) {
	dir := t.TempDir()
	b, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.EnsureServerCert([]string{"old.internal"}, nil, 365); err != nil {
		t.Fatal(err)
	}
	// 换 SAN 重入：应重签覆盖
	if err := b.EnsureServerCert([]string{"new.internal"}, nil, 365); err != nil {
		t.Fatal(err)
	}
	ok, err := sanCovers(b.Cert, []string{"new.internal"}, nil)
	if err != nil || !ok {
		t.Errorf("SAN 不匹配应重签并覆盖: ok=%v err=%v", ok, err)
	}
}

func TestVerify_RejectForeign(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	b1, _ := EnsureCA(dir1)
	_ = b1.EnsureServerCert([]string{"a.internal"}, nil, 365)
	b2, _ := EnsureCA(dir2)
	_ = b2.EnsureServerCert([]string{"a.internal"}, nil, 365)
	// 用 CA1 验 CA2 签的证书应失败
	if err := b1.Verify(b2.Cert); err == nil {
		t.Error("不同 CA 签发的证书应被拒绝")
	}
}

func TestServerCert_WithRealTLSHandshake(t *testing.T) {
	dir := t.TempDir()
	b, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.EnsureServerCert([]string{"localhost"}, []string{"127.0.0.1"}, 365); err != nil {
		t.Fatal(err)
	}
	// 服务端
	tlsCfg, err := b.TLSServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = tlsCfg
	srv.StartTLS()
	defer srv.Close()

	// 客户端信任 CA
	caPem, err := os.ReadFile(b.CACert)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPem) {
		t.Fatal("CA pool 失败")
	}
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
		Timeout:   3 * time.Second,
	}
	// httptest 地址是 127.0.0.1（SAN 含），握手应通过
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("TLS 握手失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("应 200，得到 %d", resp.StatusCode)
	}
	// 不信任 CA 的客户端应失败
	badClient := &http.Client{Timeout: 3 * time.Second}
	if _, err := badClient.Get(srv.URL); err == nil {
		t.Error("不信任 CA 的客户端握手应失败")
	} else if !strings.Contains(err.Error(), "certificate") && !strings.Contains(err.Error(), "x509") {
		t.Errorf("失败原因应是证书信任: %v", err)
	}
}

func TestTrustBundle(t *testing.T) {
	dir := t.TempDir()
	b, err := EnsureCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	pem, err := b.TrustBundlePEM()
	if err != nil || !strings.Contains(string(pem), "BEGIN CERTIFICATE") {
		t.Errorf("TrustBundle 应导出 CA PEM: %v", err)
	}
	_ = filepath.Join
}
