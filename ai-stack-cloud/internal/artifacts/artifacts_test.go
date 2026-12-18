package artifacts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// artifacts_test.go：F-D1-01 验收三条——篡改一字节被拒、伪造清单被拒、验签通过率 100%。

func newKeys(t *testing.T) (priv, pub string) {
	t.Helper()
	dir := t.TempDir()
	priv, pub, err := GenerateKeyPair(dir)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

// 验收①：制品篡改一字节 → 摘要不符被拒（reason 含「篡改」）。
func TestVerify_TamperedArtifactRejected(t *testing.T) {
	priv, pub := newKeys(t)
	artifact := filepath.Join(t.TempDir(), "model.safetensors")
	if err := os.WriteFile(artifact, []byte("weights-v1-trusted-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := FileSHA256(artifact)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Sign(sha, "qwen05b", "v1", "release-bot", priv)
	if err != nil {
		t.Fatal(err)
	}

	// 篡改一个字节
	if err := os.WriteFile(artifact, []byte("weights-v1-trusted-bytEs"), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered, err := FileSHA256(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if tampered == sha {
		t.Fatal("篡改后摘要应变化")
	}
	err = Verify(m, tampered, "qwen05b", "v1", pub)
	if err == nil {
		t.Fatal("篡改制品应被拒绝")
	}
	if !strings.Contains(err.Error(), "篡改") {
		t.Fatalf("拒绝原因应指明篡改: %v", err)
	}
}

// 验收②：清单被伪造（换私钥签名 / 改摘要重签模型名）→ 签名验证失败或调包判定。
func TestVerify_ForgedManifestRejected(t *testing.T) {
	priv, pub := newKeys(t)
	sha := "deadbeef" + strings.Repeat("a", 56) // 64 hex
	m, err := Sign(sha, "qwen05b", "v1", "release-bot", priv)
	if err != nil {
		t.Fatal(err)
	}

	// 2a. 另一把私钥重签同摘要 → 签名验证失败
	attackerPriv, _ := newKeys(t)
	forged, err := Sign(sha, "qwen05b", "v1", "attacker", attackerPriv)
	if err != nil {
		t.Fatal(err)
	}
	_ = m
	if err := Verify(forged, sha, "qwen05b", "v1", pub); err == nil {
		t.Fatal("非可信私钥签发的清单应被拒绝")
	}

	// 2b. 可信私钥签的清单，但导入声明模型名不同 → 调包判定
	if err := Verify(m, sha, "qwen72b", "v1", pub); err == nil {
		t.Fatal("模型名不符应拒绝（防调包）")
	}
	if err := Verify(m, sha, "qwen05b", "v9", pub); err == nil {
		t.Fatal("版本不符应拒绝（防调包）")
	}
}

// 验收③：正常链路 100% 通过——签名→传输（JSON roundtrip）→验签。
func TestVerify_ValidRoundtrip(t *testing.T) {
	priv, pub := newKeys(t)
	artifact := filepath.Join(t.TempDir(), "bundle.bin")
	payload := make([]byte, 1024*33)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	if err := os.WriteFile(artifact, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := FileSHA256(artifact)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Sign(sha, "med-lora", "hf-v1", "release-bot", priv)
	if err != nil {
		t.Fatal(err)
	}
	// 清单经 JSON 序列化传输后验签（签名是 base64，roundtrip 无损）
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	m2, err := ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(m2, sha, "med-lora", "hf-v1", pub); err != nil {
		t.Fatalf("正常链路应通过: %v", err)
	}
}

// 缺失清单 / 非法算法 / 非法 PEM 公钥的边界。
func TestVerify_EdgeCases(t *testing.T) {
	priv, pub := newKeys(t)
	sha := strings.Repeat("ab", 32)
	m, err := Sign(sha, "m", "v1", "s", priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(nil, sha, "m", "v1", pub); err == nil {
		t.Fatal("缺失清单应拒绝")
	}
	m.Algorithm = "ED25519"
	if err := Verify(m, sha, "m", "v1", pub); err == nil {
		t.Fatal("未知算法应拒绝")
	}
	m.Algorithm = "RSA-SHA256"
	m.Signature = "!!!not-base64!!!"
	if err := Verify(m, sha, "m", "v1", pub); err == nil {
		t.Fatal("坏签名编码应拒绝")
	}
	if _, err := LoadPublicKey(filepath.Join(t.TempDir(), "missing.pem")); err == nil {
		t.Fatal("公钥缺失应报错")
	}
	badPem := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(badPem, []byte("not a pem"), 0o600)
	if _, err := LoadPublicKey(badPem); err == nil {
		t.Fatal("非 PEM 公钥应报错")
	}
}
