package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func ev(tenant, model string) Event {
	return Event{TenantID: tenant, Model: model, APIKeyID: "key-1",
		PromptTokens: 10, CompletionToken: 20, CachedTokens: 5, Requests: 1}
}

// ---------- 先写本地 ----------

func TestAppendThenPending(t *testing.T) {
	s := newStore(t)
	if _, err := s.Append(ev("hospital-A", "qwen-0.5b")); err != nil {
		t.Fatal(err)
	}
	n, _ := s.PendingCount()
	if n != 1 {
		t.Fatalf("期望 1 条待上报，得到 %d", n)
	}
	rows, _ := s.Pending(10)
	if rows[0].event.TenantID != "hospital-A" || rows[0].event.PromptTokens != 10 {
		t.Errorf("记录内容不符: %+v", rows[0].event)
	}
	_ = s.MarkUploaded([]int64{rows[0].id})
	n, _ = s.PendingCount()
	if n != 0 {
		t.Errorf("标记后待上报应为 0，得到 %d", n)
	}
}

// 空租户拒绝（E10：租户必须云端签发）。
func TestAppendRejectsEmptyTenant(t *testing.T) {
	s := newStore(t)
	_, err := s.Append(Event{Model: "m"})
	if err == nil || !strings.Contains(err.Error(), "租户为空") {
		t.Errorf("空租户应拒绝: %v", err)
	}
}

// 并发写入安全。
func TestAppendConcurrent(t *testing.T) {
	s := newStore(t)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.Append(ev("hospital-A", "m"))
		}()
	}
	wg.Wait()
	n, _ := s.PendingCount()
	if n != 50 {
		t.Errorf("并发 50 条写入应全数落库，得到 %d", n)
	}
}

// ---------- CSV 导出 ----------

func TestExportCSV(t *testing.T) {
	s := newStore(t)
	_, _ = s.Append(ev("hospital-A", "qwen-0.5b"))
	_, _ = s.Append(ev("hospital-B", "other"))
	path := filepath.Join(t.TempDir(), "a.csv")
	n, err := s.ExportCSV("hospital-A", path)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("A 院应导出 1 条，得到 %d", n)
	}
	raw, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], "hospital-A") || strings.Contains(string(raw), "other") {
		t.Errorf("CSV 应只含 A 院数据: %s", raw)
	}
}

// ---------- 租户分区（E10：A 院不可见 B 院）----------

func TestTenantPartition(t *testing.T) {
	s := newStore(t)
	_, _ = s.Append(ev("hospital-A", "m1"))
	_, _ = s.Append(ev("hospital-B", "m2"))
	a, _ := s.ByTenant("hospital-A")
	b, _ := s.ByTenant("hospital-B")
	if len(a) != 1 || a[0].Model != "m1" {
		t.Errorf("A 院数据错误: %+v", a)
	}
	if len(b) != 1 || b[0].Model != "m2" {
		t.Errorf("B 院数据错误: %+v", b)
	}
}

// ---------- 异步上报与断网续传 ----------

type captureServer struct {
	mu       sync.Mutex
	batches  []map[string]any
	heartbeats int
	fail     bool // 模拟断网
}

func newCaptureServer() (*captureServer, *httptest.Server) {
	c := &captureServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/api/v1/usage/batch":
			c.batches = append(c.batches, body)
			w.WriteHeader(200)
		case "/api/v1/usage/heartbeat":
			c.heartbeats++
			w.WriteHeader(200)
		}
	}))
	return c, srv
}

// 上报成功：先写本地 → 异步上报 → 标记已传。
func TestUploaderFlush(t *testing.T) {
	s := newStore(t)
	_, _ = s.Append(ev("hospital-A", "m"))
	c, srv := newCaptureServer()
	defer srv.Close()
	u := NewUploader(s, UploaderConfig{
		Endpoint: srv.URL + "/api/v1/usage", TenantID: "hospital-A",
	})
	if err := u.FlushNow(); err != nil {
		t.Fatalf("上报失败: %v", err)
	}
	if len(c.batches) != 1 || c.batches[0]["tenant_id"] != "hospital-A" {
		t.Errorf("云端应收到 1 批: %+v", c.batches)
	}
	n, _ := s.PendingCount()
	if n != 0 {
		t.Errorf("上报后应清零，得到 %d 待传", n)
	}
}

// 断网续传：云端不可达 → 本地保留；恢复后自动补传。
func TestUploaderResumeAfterOutage(t *testing.T) {
	s := newStore(t)
	_, _ = s.Append(ev("hospital-A", "m1"))
	_, _ = s.Append(ev("hospital-A", "m2"))
	c, srv := newCaptureServer()
	defer srv.Close()

	u := NewUploader(s, UploaderConfig{Endpoint: srv.URL + "/api/v1/usage", TenantID: "hospital-A"})
	c.mu.Lock()
	c.fail = true // 模拟断网
	c.mu.Unlock()
	if err := u.FlushNow(); err == nil {
		t.Fatal("断网时上报应失败")
	}
	n, _ := s.PendingCount()
	if n != 2 {
		t.Errorf("断网时 2 条应全部保留本地，待传=%d", n)
	}

	c.mu.Lock()
	c.fail = false // 网络恢复
	c.mu.Unlock()
	if err := u.FlushNow(); err != nil {
		t.Fatalf("恢复后补传失败: %v", err)
	}
	n, _ = s.PendingCount()
	if n != 0 {
		t.Errorf("恢复后应全部补传，待传=%d", n)
	}
	if len(c.batches) == 0 {
		t.Error("云端应收到补传批次")
	}
}

// 心跳：周期性上报租户状态。
func TestHeartbeat(t *testing.T) {
	s := newStore(t)
	c, srv := newCaptureServer()
	defer srv.Close()
	u := NewUploader(s, UploaderConfig{
		Endpoint: srv.URL + "/api/v1/usage", TenantID: "hospital-A",
		HeartbeatEvery: 30 * time.Millisecond,
	})
	u.Start()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		hb := c.heartbeats
		c.mu.Unlock()
		if hb >= 2 {
			u.Stop()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("2 秒内未收到至少 2 次心跳")
}

// 模式切换不丢数据：离线记录的积压在切换在线后全部补传（E03）。
func TestModeSwitchNoDataLoss(t *testing.T) {
	s := newStore(t)
	// 离线阶段：只写本地，无上报
	for i := 0; i < 5; i++ {
		_, _ = s.Append(ev("hospital-A", fmt.Sprintf("m-%d", i)))
	}
	// 切换在线：启动上报器
	c, srv := newCaptureServer()
	defer srv.Close()
	u := NewUploader(s, UploaderConfig{Endpoint: srv.URL + "/api/v1/usage", TenantID: "hospital-A"})
	u.Start()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		n, _ := s.PendingCount()
		if n == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	n, _ := s.PendingCount()
	if n != 0 {
		t.Fatalf("切换在线后积压应全部补传，待传=%d", n)
	}
	total := 0
	for _, b := range c.batches {
		evs := b["events"].([]any)
		total += len(evs)
	}
	if total != 5 {
		t.Errorf("云端应收到全部 5 条，得到 %d", total)
	}
	u.Stop()
}

// ---------- 凭证吊销（E10）----------

func TestRevokedTenantStopsUpload(t *testing.T) {
	s := newStore(t)
	_, _ = s.Append(ev("hospital-A", "m"))
	dir := t.TempDir()
	revokedFile := filepath.Join(dir, "revoked.json")
	_ = os.WriteFile(revokedFile, []byte(`{"revoked":["hospital-A"]}`), 0644)

	c, srv := newCaptureServer()
	defer srv.Close()
	u := NewUploader(s, UploaderConfig{
		Endpoint: srv.URL + "/api/v1/usage", TenantID: "hospital-A",
		RevokedFileName: revokedFile,
	})
	err := u.FlushNow()
	if err == nil || !strings.Contains(err.Error(), "吊销") {
		t.Fatalf("吊销租户应停止上报: %v", err)
	}
	if len(c.batches) != 0 {
		t.Error("吊销后云端不应收到数据")
	}
	n, _ := s.PendingCount()
	if n != 1 {
		t.Error("吊销后本地数据应保留")
	}

	// 其他租户不受影响：B 院凭证正常上报
	_, _ = s.Append(ev("hospital-B", "m"))
	u2 := NewUploader(s, UploaderConfig{Endpoint: srv.URL + "/api/v1/usage", TenantID: "hospital-B"})
	if err := u2.FlushNow(); err != nil {
		t.Fatalf("未吊销租户应正常上报: %v", err)
	}
}

var _ = context.Background
