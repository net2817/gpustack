package modelctl

// gguf_test.go：GGUF 后端（llamacpp）导入校验。

import (
	"strings"
	"testing"
	"time"
)

// vllm + GGUF 来源 → Import 即拒绝（不等预下载）。
func TestImportRejectsGGUFOnVLLM(t *testing.T) {
	r, _ := newRepo(t)
	_, err := r.Import(Metadata{Name: "qwen-gguf", Version: "v1",
		Source: "hf://Qwen/Qwen2.5-7B-Instruct-GGUF", Engine: "vllm"})
	if err == nil || !strings.Contains(err.Error(), "GGUF") {
		t.Fatalf("vllm+GGUF 应在 Import 拒绝: %v", err)
	}
	// .gguf 文件扩展名同样拒绝
	if _, err := r.Import(Metadata{Name: "qwen-gguf2", Version: "v1",
		Source: "file:///models/qwen-q4_k_m.gguf", Engine: "vllm"}); err == nil {
		t.Fatal(".gguf 扩展应拒绝")
	}
}

// llamacpp + GGUF → 正常走导入闭环。
func TestImportAcceptsGGUFOnLlamaCpp(t *testing.T) {
	r, pool := newRepo(t)
	weights := makeFakeWeights(t, 1)
	r.Fetcher = func(source, dest string) (int64, string, error) {
		return defaultFetcher("file://"+weights, dest)
	}
	m, err := r.Import(Metadata{Name: "qwen-gguf-q4", Version: "v1",
		Source: "file://" + weights + "/model.gguf", Engine: "llamacpp"})
	if err != nil {
		t.Fatalf("llamacpp+GGUF 导入应成功: %v", err)
	}
	if m.Engine != "llamacpp" {
		t.Errorf("engine=%s", m.Engine)
	}
	done, err := r.WaitReady("qwen-gguf-q4", "v1", 3*time.Second)
	if err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if done.Status != StatusReady {
		t.Errorf("终态 %s", done.Status)
	}
	_ = pool
}
