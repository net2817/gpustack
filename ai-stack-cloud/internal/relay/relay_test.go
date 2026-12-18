package relay

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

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
