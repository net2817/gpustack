package cloudgw

// quota_test.go：TPM / 并发上限 / 月度限额 三重新增限制。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// slowUpstream 慢上游（让并发窗口可观测）。
func slowUpstream(delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-s", "object": "chat.completion", "model": "m1",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 50},
		})
	}))
}

// fakeMonthly 可编程月度用量。
type fakeMonthly struct {
	mu   sync.Mutex
	used map[string]int64
}

func (f *fakeMonthly) MonthTokens(key string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.used[key], nil
}

func TestTPMLimit(t *testing.T) {
	// tpm_limit=300：单次请求 150 tokens（100 prompt + 50 completion）
	up := slowUpstream(0)
	defer up.Close()
	g, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k1", Name: "a", Project: "p", TPMLimit: 300}},
		Routes: map[string][]Target{"r": {{Model: "m1", Weight: 1, URL: up.URL}}},
	}, &captureMeter{})
	body := `{"model":"r","messages":[]}`
	do := func() int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("X-API-Key", "k1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	// 第 1、2 次成功（150×2=300 恰好达限）；第 3 次起 TPM 拦截
	if c := do(); c != 200 {
		t.Fatalf("第1次应 200，得到 %d", c)
	}
	if c := do(); c != 200 {
		t.Fatalf("第2次应 200，得到 %d", c)
	}
	for i := 3; i <= 5; i++ {
		if c := do(); c != 429 {
			t.Errorf("第%d次应 429（TPM），得到 %d", i, c)
		}
	}
	// 429 文案含 TPM 标识
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "TPM") {
		t.Errorf("文案应含 TPM: %s", w.Body.String())
	}
}

func TestConcurrencyLimit(t *testing.T) {
	up := slowUpstream(300 * time.Millisecond)
	defer up.Close()
	g, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k1", Name: "a", Project: "p", Concurrency: 2}},
		Routes: map[string][]Target{"r": {{Model: "m1", Weight: 1, URL: up.URL}}},
	}, &captureMeter{})
	body := `{"model":"r","messages":[]}`
	// 并发 4 路：2 个 200，2 个 429
	var mu sync.Mutex
	codes := []int{}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
			r.Header.Set("X-API-Key", "k1")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			mu.Lock()
			codes = append(codes, w.Code)
			if w.Code == 401 {
				t.Logf("401 body: %s", w.Body.String())
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	ok, limited := 0, 0
	for _, c := range codes {
		if c == 200 {
			ok++
		} else if c == 429 {
			limited++
		}
	}
	if ok != 2 || limited != 2 {
		t.Errorf("并发 2 上限：应 2 成功 2 拒绝，得到 %v", codes)
	}
	// 释放后可再次进入（并发计数正确回收）
	time.Sleep(350 * time.Millisecond)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("释放后应 200，得到 %d", w.Code)
	}
}

func TestMonthlyQuotaGate(t *testing.T) {
	up := slowUpstream(0)
	defer up.Close()
	fm := &fakeMonthly{used: map[string]int64{"a": 100, "b": 1000001}}
	g, _ := New(&Config{
		Keys: []KeyConfig{
			{Key: "k-under", Name: "a", Project: "p", MonthlyTokenQuota: 1000000},
			{Key: "k-over", Name: "b", Project: "p", MonthlyTokenQuota: 1000000},
			{Key: "k-noquota", Name: "c", Project: "p"}, // quota=0 不检查
		},
		Routes: map[string][]Target{"r": {{Model: "m1", Weight: 1, URL: up.URL}}},
	}, &captureMeter{})
	g.WithMonthlyQuota(fm)
	body := `{"model":"r","messages":[]}`
	do := func(key string) int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("X-API-Key", key)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	if c := do("k-under"); c != 200 {
		t.Errorf("配额内应 200，得到 %d", c)
	}
	if c := do("k-over"); c != 429 {
		t.Errorf("超月度限额应 429，得到 %d", c)
	}
	if c := do("k-noquota"); c != 200 {
		t.Errorf("未配 quota 应不检查，得到 %d", c)
	}
	// 月度文案
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-API-Key", "k-over")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "月度限额") {
		t.Errorf("文案应含 月度限额: %s", w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("月度 429 应带 Retry-After")
	}
}

func TestInflightReleasedOnEarlyExit(t *testing.T) {
	// 并发计数在早退路径（月度超限）也必须释放——否则 key 会永久卡死
	up := slowUpstream(0)
	defer up.Close()
	fm := &fakeMonthly{used: map[string]int64{"b": 999999}}
	g, _ := New(&Config{
		Keys: []KeyConfig{
			{Key: "k-over", Name: "b", Project: "p", Concurrency: 1, MonthlyTokenQuota: 100},
		},
		Routes: map[string][]Target{"r": {{Model: "m1", Weight: 1, URL: up.URL}}},
	}, &captureMeter{})
	g.WithMonthlyQuota(fm)
	body := `{"model":"r","messages":[]}`
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("X-API-Key", "k-over")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != 429 {
			t.Fatalf("第%d次应 429", i+1)
		}
	}
	// g.inflight["k-over"] 应始终 0（每次早退都释放）
	g.mu.Lock()
	n := g.inflight["k-over"]
	g.mu.Unlock()
	if n != 0 {
		t.Errorf("早退后 in-flight 应为 0，得到 %d（泄漏）", n)
	}
	_ = fmt.Sprint()
}
