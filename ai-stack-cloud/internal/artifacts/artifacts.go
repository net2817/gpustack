// Package artifacts 实现模型制品签名与验签（PRD F-D1-01，N1 第一项）。
//
// 语义对标 cosign 的 detached signing（简化为本平台可运维形态）：
//   - 签名对象 = 制品 sha256 摘要（不签全量字节，签名文件与制品分离传输）
//   - 签名清单（Manifest）= {artifact, model, version, sha256, signed_at, signer, algorithm}
//   - 私钥 = PEM PKCS#1/PKCS#8 RSA（部署侧可复用 certs 包 CA 独立签发一把签名钥；
//     公钥分发给所有导入端）
//   - 验签 = ①清单 sha256 与实际制品重算一致（防篡改）②签名与摘要+公钥一致（防伪造）
//     ③清单 model@version 与导入声明一致（防调包）
//
// 验收（PRD）：篡改一个字节的模型包导入被拒并留 reason；验签通过率 100%。
//
// 不做：证书链信任（导入端只配单把公钥，keystore 轮换 P2）、Tlog 透明账本（规模化触发）。
package artifacts

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// Manifest 制品签名清单（随制品一起分发，通常为 <artifact>.manifest.json）。
type Manifest struct {
	Artifact  string `json:"artifact"`            // 制品路径或标识（审计用，不参与验签判定）
	Model     string `json:"model"`               // 模型名（导入端与导入声明核对）
	Version   string `json:"version"`             // 模型版本
	SHA256    string `json:"sha256"`              // 制品摘要（hex；目录制品=清单文件树哈希）
	SignedAt  string `json:"signed_at"`           // RFC3339
	Signer    string `json:"signer"`              // 签名者标识（审计用）
	Algorithm string `json:"algorithm"`           // 固定 RSA-SHA256（v1 唯一算法）
	Signature string `json:"signature"`           // base64(SHA256(sha256HexBytes) 的 RSA 签名)
}

// GenerateKeyPair 生成签名密钥对：private.pem（0600）+ public.pem（0644）。
func GenerateKeyPair(dir string) (privPath, pubPath string, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", fmt.Errorf("生成签名密钥: %w", err)
	}
	privDER := x509.MarshalPKCS1PrivateKey(key)
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: privDER})
	privPath = dir + "/signing-key.pem"
	if err := os.WriteFile(privPath, privPEM, 0o600); err != nil {
		return "", "", fmt.Errorf("写私钥: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", "", fmt.Errorf("序列化公钥: %w", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	pubPath = dir + "/signing-pub.pem"
	if err := os.WriteFile(pubPath, pubPEM, 0o644); err != nil {
		return "", "", fmt.Errorf("写公钥: %w", err)
	}
	return privPath, pubPath, nil
}

// LoadPublicKey 读取 PEM 公钥（PKIX PublicKey 或 x509 证书内嵌公钥均可）。
func LoadPublicKey(path string) (*rsa.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读公钥 %s: %w", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("公钥 %s 不是 PEM", path)
	}
	if block.Type == "CERTIFICATE" {
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("解析证书: %w", err)
		}
		rk, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("证书公钥不是 RSA")
		}
		return rk, nil
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("解析公钥: %w", err)
	}
	rk, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("公钥不是 RSA")
	}
	return rk, nil
}

// LoadPrivateKey 读取 PEM 私钥（PKCS#1 或 PKCS#8）。
func LoadPrivateKey(path string) (*rsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读私钥 %s: %w", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("私钥 %s 不是 PEM", path)
	}
	if block.Type == "RSA PRIVATE KEY" {
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("解析 PKCS#8: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("私钥不是 RSA")
	}
	return rk, nil
}

// digestBytes 待签字节 = 摘要 hex 的规范 ASCII（跨端可复算，不签文件本身）。
func digestBytes(sha256Hex string) []byte {
	return []byte(sha256Hex)
}

// FileSHA256 单文件摘要（导入端/签发端共用同一实现）。
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("打开制品: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("读制品: %w", err)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// Sign 生成签名清单（sha256Hex 由调用方传入——目录制品的树哈希由上层定义）。
func Sign(sha256Hex, model, version, signer, privKeyPath string) (*Manifest, error) {
	key, err := LoadPrivateKey(privKeyPath)
	if err != nil {
		return nil, err
	}
	d := digestBytes(sha256Hex)
	sum := sha256.Sum256(d)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return nil, fmt.Errorf("签名: %w", err)
	}
	return &Manifest{
		Model: model, Version: version, SHA256: sha256Hex,
		SignedAt: time.Now().UTC().Format(time.RFC3339), Signer: signer,
		Algorithm: "RSA-SHA256", Signature: base64.StdEncoding.EncodeToString(sig),
	}, nil
}

// Verify 验签（三层判定，任一失败返回具体 reason）：
//  1. actualSHA256 与清单 SHA256 一致 —— 制品未被篡改
//  2. 签名与摘要一致（公钥验证） —— 清单未被伪造
//  3. model@version 与导入声明一致 —— 制品与声明对应（防调包）
func Verify(m *Manifest, actualSHA256, wantModel, wantVersion, pubKeyPath string) error {
	if m == nil {
		return errors.New("签名清单缺失")
	}
	if m.Algorithm != "RSA-SHA256" {
		return fmt.Errorf("不支持的签名算法 %q", m.Algorithm)
	}
	if actualSHA256 != m.SHA256 {
		return fmt.Errorf("制品摘要不符（清单 %s ≠ 实际 %s）——制品被篡改或清单过期", m.SHA256, actualSHA256)
	}
	pub, err := LoadPublicKey(pubKeyPath)
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil {
		return fmt.Errorf("签名解码失败: %w", err)
	}
	d := digestBytes(m.SHA256)
	sum := sha256.Sum256(d)
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return fmt.Errorf("签名验证失败——清单非可信私钥签发: %w", err)
	}
	if wantModel != "" && m.Model != wantModel {
		return fmt.Errorf("模型名不符（清单 %s ≠ 导入 %s）——疑似调包", m.Model, wantModel)
	}
	if wantVersion != "" && m.Version != wantVersion {
		return fmt.Errorf("版本不符（清单 %s ≠ 导入 %s）——疑似调包", m.Version, wantVersion)
	}
	return nil
}

// ParseManifest 从 JSON 解析清单。
func ParseManifest(raw []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("清单解析失败: %w", err)
	}
	return &m, nil
}

// Marshal 清单序列化（签发侧落盘用，稳定字段序由结构体顺序保证）。
func (m *Manifest) Marshal() ([]byte, error) { return json.MarshalIndent(m, "", "  ") }
