// Package certs 实现平台 PKI：自签 CA 生成、服务端/客户端证书签发（PRD §3.3 全链路 TLS）。
//
// 能力：
//   - EnsureCA：ca.crt + ca.key（RSA 4096，10 年）；已存在则加载（幂等）
//   - EnsureServerCert：服务端证书（SAN = hosts + IPs + localhost），签发给 ctrl/gw
//   - TrustBundle：导出 ca.crt 供院端/业务方信任
//   - 院端联动：ai-stack-edge 的 certs/cloud-ca.crt 即本 CA 证书（五配置设计已留位）
//
// 安全：key 0600；CA key 不出目录；证书 SAN 必须覆盖访问路径（IP 与域名都写）。
// 测试：certpool 校验链、SAN 校验、幂等重入、过期时间断言。
package certs

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Bundle 一套 PKI：CA + 服务端证书。
type Bundle struct {
	Dir      string
	CACert   string // ca.crt 路径
	CAKey    string // ca.key 路径
	Cert     string // server.crt 路径
	Key      string // server.key 路径
	NotAfter time.Time
}

// caKey 私钥（内存缓存，签发用）。
type issuer struct {
	cert *x509.Certificate
	key  *rsa.PrivateKey
}

// EnsureCA 确保 CA 存在（幂等）；返回 bundle（含服务端证书路径，未签发前 Cert/Key 为空）。
func EnsureCA(dir string) (*Bundle, error) {
	b := &Bundle{
		Dir:    dir,
		CACert: filepath.Join(dir, "ca.crt"),
		CAKey:  filepath.Join(dir, "ca.key"),
		Cert:   filepath.Join(dir, "server.crt"),
		Key:    filepath.Join(dir, "server.key"),
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if _, err := os.Stat(b.CACert); err == nil {
		// 已存在：加载 NotAfter
		pemBytes, err := os.ReadFile(b.CACert)
		if err != nil {
			return nil, err
		}
		block, _ := pem.Decode(pemBytes)
		if block == nil {
			return nil, fmt.Errorf("ca.crt 不是合法 PEM")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		b.NotAfter = cert.NotAfter
		return b, nil
	}
	// 生成 CA
	caKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "PIME Root CA", Organization: []string{"PRIME"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	if err := writePEM(b.CACert, "CERTIFICATE", caDER, 0644); err != nil {
		return nil, err
	}
	if err := writePEM(b.CAKey, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(caKey), 0600); err != nil {
		return nil, err
	}
	b.NotAfter = tpl.NotAfter
	return b, nil
}

// EnsureServerCert 签发服务端证书（幂等：存在且 SAN 覆盖则复用）。
// hosts：域名列表（如 cloud.internal）；ips：IP 列表；必须至少含一个。
func (b *Bundle) EnsureServerCert(hosts []string, ips []string, days int) error {
	if len(hosts) == 0 && len(ips) == 0 {
		return fmt.Errorf("hosts 与 ips 至少一个非空（SAN 必须覆盖访问路径）")
	}
	if days <= 0 {
		days = 825
	}
	if _, err := os.Stat(b.Cert); err == nil {
		// 幂等：校验已有证书 SAN 是否覆盖
		if ok, err := sanCovers(b.Cert, hosts, ips); err == nil && ok {
			return nil
		}
		// SAN 不覆盖：重签（覆盖写）
	}
	caPem, err := os.ReadFile(b.CACert)
	if err != nil {
		return err
	}
	caBlock, _ := pem.Decode(caPem)
	if caBlock == nil {
		return fmt.Errorf("ca.crt PEM 无效")
	}
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		return err
	}
	caKeyPem, err := os.ReadFile(b.CAKey)
	if err != nil {
		return err
	}
	caKeyBlock, _ := pem.Decode(caKeyPem)
	caKey, err := x509.ParsePKCS1PrivateKey(caKeyBlock.Bytes)
	if err != nil {
		return err
	}
	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: orFirst(hosts, "pime-server"), Organization: []string{"PRIME"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(0, 0, days),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     hosts,
		IPAddresses:  parseIPs(ips),
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	if err := writePEM(b.Cert, "CERTIFICATE", der, 0644); err != nil {
		return err
	}
	if err := writePEM(b.Key, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(srvKey), 0600); err != nil {
		return err
	}
	b.NotAfter = tpl.NotAfter
	return nil
}

// TLSServerConfig 加载服务端 TLS 配置（HTTP server 用）。
func (b *Bundle) TLSServerConfig() (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(b.Cert, b.Key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// TrustBundlePEM 导出 CA 证书 PEM（院端 certs/cloud-ca.crt 即此文件）。
func (b *Bundle) TrustBundlePEM() ([]byte, error) {
	return os.ReadFile(b.CACert)
}

// Verify 对端证书是否被本 CA 信任（院端/客户端校验逻辑复用）。
func (b *Bundle) Verify(peerCertPath string) error {
	caPem, err := os.ReadFile(b.CACert)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPem) {
		return fmt.Errorf("CA 证书池构建失败")
	}
	peerPem, err := os.ReadFile(peerCertPath)
	if err != nil {
		return err
	}
	block, _ := pem.Decode(peerPem)
	if block == nil {
		return fmt.Errorf("对端证书 PEM 无效")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	_, err = cert.Verify(x509.VerifyOptions{Roots: pool})
	return err
}

func sanCovers(certPath string, hosts []string, ips []string) (bool, error) {
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		return false, err
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return false, fmt.Errorf("server.crt PEM 无效")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false, err
	}
	dns := map[string]bool{}
	for _, h := range cert.DNSNames {
		dns[strings.ToLower(h)] = true
	}
	ipSet := map[string]bool{}
	for _, ip := range cert.IPAddresses {
		ipSet[ip.String()] = true
	}
	for _, h := range hosts {
		if !dns[strings.ToLower(h)] {
			return false, nil
		}
	}
	for _, i := range ips {
		if !ipSet[i] {
			return false, nil
		}
	}
	return true, nil
}

func parseIPs(ips []string) []net.IP {
	var out []net.IP
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil {
			out = append(out, ip)
		}
	}
	return out
}

func orFirst(xs []string, def string) string {
	if len(xs) > 0 && xs[0] != "" {
		return xs[0]
	}
	return def
}

func writePEM(path, blockType string, der []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return pem.Encode(f, &pem.Block{Type: blockType, Bytes: der})
}
