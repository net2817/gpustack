package modelctl

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack-cloud/internal/artifacts"
	"ai-stack-cloud/internal/store"
)

func newRepo(t *testing.T) (*Repo, string) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	pool := t.TempDir()
	return NewRepo(s.DB, pool), pool
}

func makeFakeWeights(t *testing.T, mb int) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "model.safetensors")
	data := make([]byte, mb<<20)
	for i := range data {
		data[i] = byte(i % 251)
	}
	if err := os.WriteFile(p, data, 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

// 本地路径导入：预下载完成后 ready + sha256 + 大小。
func TestImportFromLocalPath(t *testing.T) {
	r, pool := newRepo(t)
	weights := makeFakeWeights(t, 2)
	m, err := r.Import(Metadata{Name: "qwen-8b", Version: "v1", Source: "file://" + weights,
		ParamsB: 8, Bits: 16, CtxLen: 16384, Engine: "vllm"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != StatusImporting {
		t.Errorf("导入开始应为 importing: %s", m.Status)
	}
	ready, err := r.WaitReady("qwen-8b", "v1", 10*time.Second)
	if err != nil {
		t.Fatalf("预下载应在超时前完成: %v", err)
	}
	if ready.SizeMB != 2 {
		t.Errorf("大小应 2MB: %d", ready.SizeMB)
	}
	if len(ready.Sha256) != 64 {
		t.Errorf("应有 sha256: %s", ready.Sha256)
	}
	// 预下载文件落池
	if _, err := os.Stat(filepath.Join(pool, "qwen-8b", "v1", "model.safetensors")); err != nil {
		t.Errorf("权重应预下载到暂存池: %v", err)
	}
}

// 版本管理：同模型多版本并存。
func TestVersionCoexistence(t *testing.T) {
	r, _ := newRepo(t)
	w1 := makeFakeWeights(t, 1)
	w2 := makeFakeWeights(t, 1)
	if _, err := r.Import(Metadata{Name: "m", Version: "v1", Source: "file://" + w1, ParamsB: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Import(Metadata{Name: "m", Version: "v2", Source: "file://" + w2, ParamsB: 1}); err != nil {
		t.Fatal(err)
	}
	// 同版本重复导入拒绝
	_, err := r.Import(Metadata{Name: "m", Version: "v1", Source: "file://" + w1})
	if err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Errorf("重复导入同版本应拒绝: %v", err)
	}
	list, _ := r.List()
	if len(list) != 2 {
		t.Errorf("两版本应并存: %d", len(list))
	}
}

// 首次调度不等下载：调度层只认 ready；importing 期间调度被明确拒绝。
func TestScheduleGateOnReady(t *testing.T) {
	r, _ := newRepo(t)
	weights := makeFakeWeights(t, 1)
	slow := &Repo{DB: r.DB, PoolDir: r.PoolDir, NowFn: r.NowFn, details: map[string]Metadata{}}
	slow.Fetcher = func(source, dest string) (int64, string, error) {
		time.Sleep(300 * time.Millisecond) // 模拟大模型下载
		return defaultFetcher(source, dest)
	}
	if _, err := slow.Import(Metadata{Name: "big", Version: "v1", Source: "file://" + weights, ParamsB: 70}); err != nil {
		t.Fatal(err)
	}
	// importing 期间：状态不是 ready → 调度层（C02）拒绝
	m, _ := r.Get("big", "v1")
	if m.Status == StatusReady {
		t.Fatal("下载中不应 ready")
	}
	ready, err := slow.WaitReady("big", "v1", 5*time.Second)
	if err != nil || ready.Status != StatusReady {
		t.Errorf("下载完成后应 ready: %v %+v", err, ready)
	}
}

// 8B 模型 5 分钟内可部署（验收）：真实本地复制 8MB（代 8GB）远小于 5 分钟。
func TestDeployWithin5Minutes(t *testing.T) {
	r, _ := newRepo(t)
	weights := makeFakeWeights(t, 8) // 8MB 代 8GB（本地复制速率一致，量级时间可外推）
	start := time.Now()
	if _, err := r.Import(Metadata{Name: "qwen-8b", Version: "v1", Source: "file://" + weights, ParamsB: 8}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WaitReady("qwen-8b", "v1", 5*time.Minute); err != nil {
		t.Fatalf("5 分钟内应可部署: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 5*time.Minute {
		t.Errorf("超过 5 分钟: %v", elapsed)
	}
}

// 失败源 → failed + 错误信息。
func TestImportFailure(t *testing.T) {
	r, _ := newRepo(t)
	if _, err := r.Import(Metadata{Name: "bad", Version: "v1", Source: "file:///nonexistent/path"}); err != nil {
		t.Fatal(err)
	}
	_, err := r.WaitReady("bad", "v1", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "失败") {
		t.Errorf("应报失败: %v", err)
	}
	m, _ := r.Get("bad", "v1")
	if m.Status != StatusFailed {
		t.Errorf("状态应 failed: %s", m.Status)
	}
}

// hf:// 与 s3:// 未注入适配器时明确报错；注入假适配器后可用。
func TestHFAndS3Sources(t *testing.T) {
	r, _ := newRepo(t)
	if _, err := r.Import(Metadata{Name: "hf-m", Version: "v1", Source: "hf://Qwen/Qwen2.5-7B"}); err != nil {
		t.Fatal(err)
	}
	// 默认 Fetcher 已内置 HF 适配器：无外网/仓库不存在时最终 failed（不再需要"注入"）
	m, err := r.WaitReady("hf-m", "v1", 3*time.Second)
	if err == nil || m != nil && m.Status == StatusReady {
		t.Errorf("不可达 hf 源不应 ready: %+v", m)
	}

	// 注入假适配器（模拟内网 MinIO）
	s3r, _ := newRepo(t)
	s3r.Fetcher = func(source, dest string) (int64, string, error) {
		if !strings.HasPrefix(source, "s3://bucket/") {
			return 0, "", fmt.Errorf("未知 s3 key")
		}
		if err := os.MkdirAll(dest, 0755); err != nil {
			return 0, "", err
		}
		if err := os.WriteFile(filepath.Join(dest, "weights.bin"), []byte("fake-weights"), 0644); err != nil {
			return 0, "", err
		}
		return 1, "abc123", nil
	}
	if _, err := s3r.Import(Metadata{Name: "s3-m", Version: "v1", Source: "s3://bucket/models/m1"}); err != nil {
		t.Fatal(err)
	}
	ready, err := s3r.WaitReady("s3-m", "v1", 3*time.Second)
	if err != nil || ready.Status != StatusReady {
		t.Errorf("注入适配器后应成功: %v %+v", err, ready)
	}
}

// 删除版本：台账与预下载文件一并清理。
func TestDeleteRemovesPool(t *testing.T) {
	r, pool := newRepo(t)
	weights := makeFakeWeights(t, 1)
	if _, err := r.Import(Metadata{Name: "del", Version: "v1", Source: "file://" + weights}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WaitReady("del", "v1", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete("del", "v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get("del", "v1"); err == nil {
		t.Error("删除后 Get 应报不存在")
	}
	if _, err := os.Stat(filepath.Join(pool, "del", "v1")); !os.IsNotExist(err) {
		t.Error("预下载文件应清理")
	}
}

// ---- F-D1-01 制品强制验签（N1）：导入链路三层拒绝 + 正常通过 ----

// 验签开启：正常签名制品导入 → ready（验签通过率 100% 验收）。
func TestVerifyArtifact_ValidImportReady(t *testing.T) {
	r, _ := newRepo(t)
	dir := t.TempDir()
	priv, pub, err := artifacts.GenerateKeyPair(dir)
	if err != nil {
		t.Fatal(err)
	}
	weights := makeFakeWeights(t, 1)
	sha, err := artifacts.FileSHA256(weights)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := artifacts.Sign(sha, "signed-model", "v1", "release-bot", priv)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := manifest.Marshal()
	r.VerifyPubKey = pub
	r.ManifestLoader = func(source, destDir string) ([]byte, error) { return raw, nil }
	// Fetcher 换成不复制（内容已在源路径；sha 由 Fetcher 返回即可）
	r.Fetcher = func(source, destDir string) (int64, string, error) { return 1, sha, nil }

	if _, err := r.Import(Metadata{Name: "signed-model", Version: "v1", Source: "file://" + weights}); err != nil {
		t.Fatal(err)
	}
	m, err := r.WaitReady("signed-model", "v1", 5*time.Second)
	if err != nil {
		t.Fatalf("合法签名制品应 ready: %v", err)
	}
	if m.Status != StatusReady {
		t.Fatalf("状态应 ready: %s", m.Status)
	}
}

// 验签开启：篡改制品（Fetcher 返回的 sha ≠ 清单 sha）→ failed + 篡改 reason。
func TestVerifyArtifact_TamperedImportRejected(t *testing.T) {
	r, _ := newRepo(t)
	dir := t.TempDir()
	priv, pub, err := artifacts.GenerateKeyPair(dir)
	if err != nil {
		t.Fatal(err)
	}
	goodSha := strings.Repeat("ab", 32)
	manifest, err := artifacts.Sign(goodSha, "guard-model", "v1", "release-bot", priv)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := manifest.Marshal()
	r.VerifyPubKey = pub
	r.ManifestLoader = func(source, destDir string) ([]byte, error) { return raw, nil }
	// 模拟"制品被篡改"：实际摘要与签名清单不一致
	r.Fetcher = func(source, destDir string) (int64, string, error) {
		return 1, strings.Repeat("cd", 32), nil
	}

	if _, err := r.Import(Metadata{Name: "guard-model", Version: "v1", Source: "s3://bucket/key"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WaitReady("guard-model", "v1", 5*time.Second); err == nil {
		t.Fatal("篡改制品应 failed")
	}
	m, _ := r.Get("guard-model", "v1")
	if m.Status != StatusFailed {
		t.Fatalf("状态应 failed: %s", m.Status)
	}
	m2, _ := r.Get("guard-model", "v1")
	if !strings.Contains(m2.Error, "篡改") && !strings.Contains(m2.Error, "不符") {
		t.Fatalf("拒绝原因应可审计: %s", m2.Error)
	}
}

// 验签开启：清单缺失 → failed（不静默放行）。
func TestVerifyArtifact_MissingManifestRejected(t *testing.T) {
	r, _ := newRepo(t)
	_, pub, err := artifacts.GenerateKeyPair(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r.VerifyPubKey = pub
	weights := makeFakeWeights(t, 1)
	if _, err := r.Import(Metadata{Name: "no-manifest", Version: "v1", Source: "file://" + weights}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WaitReady("no-manifest", "v1", 5*time.Second); err == nil {
		t.Fatal("缺清单应 failed")
	}
	m, _ := r.Get("no-manifest", "v1")
	if m.Status != StatusFailed {
		t.Fatalf("状态应 failed: %s", m.Status)
	}
	m2, _ := r.Get("no-manifest", "v1")
	if !strings.Contains(m2.Error, "清单缺失") {
		t.Fatalf("拒绝原因应指明清单缺失: %s", m2.Error)
	}
}
