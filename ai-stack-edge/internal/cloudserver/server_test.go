package cloudserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack/internal/usage"
)

func newServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatalf("创建云端服务: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// realUploader 用真实的院端 usage.Store + Uploader 对接云端（契约端到端）。
func realUploader(t *testing.T, s *Server, tenant string) (*usage.Store, *usage.Uploader, *httptest.Server) {
	t.Helper()
	store, err := usage.OpenStore(filepath.Join(t.TempDir(), "edge.db"))
	if err != nil {
		t.Fatalf("创建院端存储: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	token := "tok-" + tenant
	if err := s.SetToken(token, tenant); err != nil {
		t.Fatalf("绑定凭证: %v", err)
	}
	up := usage.NewUploader(store, usage.UploaderConfig{
		Endpoint: srv.URL + "/api/v1/usage",
		TenantID: tenant,
		Token:    token,
	})
	return store, up, srv
}

// 端到端：院端真实 Uploader 上报 → 云端入库 → 按租户分区查询。
func TestEndToEnd_RealUploaderToCloud(t *testing.T) {
	s := newServer(t)
	store, up, _ := realUploader(t, s, "hospital-A")
	for i := 0; i < 3; i++ {
		_, _ = store.Append(usage.Event{
			Ts: "2026-12-16T07:00:0" + fmt.Sprint(i) + "Z", TenantID: "hospital-A",
			Model: "qwen2.5-0.5b-instruct", APIKeyID: "ak-1",
			PromptTokens: 10, CompletionToken: 5, Requests: 1,
		})
	}
	if err := up.FlushNow(); err != nil {
		t.Fatalf("院端上报失败: %v", err)
	}
	if n := s.EventCount("hospital-A"); n != 3 {
		t.Fatalf("云端应落库 3 条，得到 %d", n)
	}
	if n, _ := store.PendingCount(); n != 0 {
		t.Fatalf("院端待传应清零，得到 %d", n)
	}
}

// 租户隔离：A 院数据只进 A 分区，B 院看不到。
func TestTenantPartition(t *testing.T) {
	s := newServer(t)
	storeA, _, _ := realUploader(t, s, "hospital-A")
	storeB, upB, _ := realUploader(t, s, "hospital-B")
	_, _ = storeA.Append(usage.Event{Ts: "2026-12-16T07:00:00Z", TenantID: "hospital-A", Model: "m1", Requests: 1})
	_, _ = storeB.Append(usage.Event{Ts: "2026-12-16T07:01:00Z", TenantID: "hospital-B", Model: "m2", Requests: 1})
	_ = upB.FlushNow()
	if s.EventCount("hospital-A") != 0 || s.EventCount("hospital-B") != 1 {
		t.Fatalf("分区计数错误: A=%d B=%d", s.EventCount("hospital-A"), s.EventCount("hospital-B"))
	}
}

func newEdgeStore(t *testing.T) *usage.Store {
	t.Helper()
	st, err := usage.OpenStore(filepath.Join(t.TempDir(), "edge-b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// 鉴权：无凭证 / 未知凭证 → 401；租户声明不一致 → 403。
func TestAuthAndTenantBoundary(t *testing.T) {
	s := newServer(t)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	_ = s.SetToken("tok-A", "hospital-A")

	post := func(token, body string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+"/api/v1/usage/batch", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp
	}

	if r := post("", `{"tenant_id":"hospital-A","events":[]}`); r.StatusCode != 401 {
		t.Errorf("无凭证应 401，得到 %d", r.StatusCode)
	}
	if r := post("tok-wrong", `{"tenant_id":"hospital-A","events":[]}`); r.StatusCode != 401 {
		t.Errorf("未知凭证应 401，得到 %d", r.StatusCode)
	}
	if r := post("tok-A", `{"tenant_id":"hospital-B","events":[]}`); r.StatusCode != 403 {
		t.Errorf("租户不符应 403，得到 %d", r.StatusCode)
	}
	// 事件级越权：外层 tenant 正确但事件里伪造 B 院
	if r := post("tok-A", `{"tenant_id":"hospital-A","events":[{"ts":"2026-12-16T07:00:00Z","tenant_id":"hospital-B","model":"m"}]}`); r.StatusCode != 403 {
		t.Errorf("事件级越权应 403，得到 %d", r.StatusCode)
	}
}

// 吊销：token 吊销后院端上报被 401 拒绝，数据保留本地。
func TestRevokeKeepsLocalData(t *testing.T) {
	s := newServer(t)
	store, up, _ := realUploader(t, s, "hospital-A")
	_, _ = store.Append(usage.Event{Ts: "2026-12-16T07:00:00Z", TenantID: "hospital-A", Model: "m", Requests: 1})

	token := "tok-hospital-A"
	s.RevokeToken(token)
	if err := up.FlushNow(); err == nil {
		t.Fatal("吊销后上报应失败")
	}
	if n := s.EventCount("hospital-A"); n != 0 {
		t.Errorf("吊销后云端不应收到数据，得到 %d 条", n)
	}
	if n, _ := store.PendingCount(); n != 1 {
		t.Errorf("吊销后院端数据应保留，待传=%d", n)
	}
	// 轮换新凭证后恢复上报
	_ = s.SetToken("tok-A2", "hospital-A")
	up2 := usage.NewUploader(store, usage.UploaderConfig{
		Endpoint: upEndpoint(t, s), TenantID: "hospital-A", Token: "tok-A2",
	})
	if err := up2.FlushNow(); err != nil {
		t.Fatalf("新凭证应恢复上报: %v", err)
	}
	if n := s.EventCount("hospital-A"); n != 1 {
		t.Errorf("新凭证上报应落库，得到 %d", n)
	}
}

func upEndpoint(t *testing.T, s *Server) string {
	t.Helper()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv.URL + "/api/v1/usage"
}

// 字段校验：空 model / 坏 ts / 空 events / 超大批 → 400/413。
func TestValidation(t *testing.T) {
	s := newServer(t)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	_ = s.SetToken("tok-A", "hospital-A")
	post := func(body string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+"/api/v1/usage/batch", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok-A")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp
	}
	cases := []struct {
		name string
		body string
		want int
	}{
		{"空events", `{"tenant_id":"hospital-A","events":[]}`, 400},
		{"缺model", `{"tenant_id":"hospital-A","events":[{"ts":"2026-12-16T07:00:00Z"}]}`, 400},
		{"坏ts", `{"tenant_id":"hospital-A","events":[{"ts":"yesterday","model":"m"}]}`, 400},
	}
	for _, c := range cases {
		if r := post(c.body); r.StatusCode != c.want {
			t.Errorf("%s: 期望 %d 得到 %d", c.name, c.want, r.StatusCode)
		}
	}
	// 超大批
	var evs []string
	for i := 0; i < 1001; i++ {
		evs = append(evs, `{"ts":"2026-12-16T07:00:00Z","model":"m"}`)
	}
	big := `{"tenant_id":"hospital-A","events":[` + strings.Join(evs, ",") + `]}`
	if r := post(big); r.StatusCode != 413 {
		t.Errorf("超大批应 413，得到 %d", r.StatusCode)
	}
	// 合法事件（事件不带 tenant_id —— 院端 Event 序列化时 TenantID 常为空，云端以凭证归属）
	if r := post(`{"tenant_id":"hospital-A","events":[{"ts":"2026-12-16T07:00:00Z","model":"m","prompt_tokens":3,"completion_tokens":4,"requests":1}]}`); r.StatusCode != 200 {
		t.Errorf("合法批应 200，得到 %d", r.StatusCode)
	}
}

// 心跳：入库可查；summary 需管理凭证且按租户聚合。
func TestHeartbeatAndSummary(t *testing.T) {
	s := newServer(t)
	store, up, srv := realUploader(t, s, "hospital-A")
	_, _ = store.Append(usage.Event{Ts: "2026-12-16T07:00:00Z", TenantID: "hospital-A", Model: "m1", PromptTokens: 7, Requests: 2})
	_ = up.FlushNow()

	// 心跳：直接打服务端心跳接口（Uploader 心跳周期默认 1h，此处用真实时钟）
	now := time.Now().UTC().Format(time.RFC3339)
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/usage/heartbeat",
		strings.NewReader(`{"tenant_id":"hospital-A","ts":"`+now+`"}`))
	req.Header.Set("Authorization", "Bearer tok-hospital-A")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("心跳应 200，得到 %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	age, ok := s.HeartbeatAge("hospital-A")
	if !ok {
		t.Fatal("心跳后应可查")
	}
	if age < -time.Second || age > time.Minute {
		t.Errorf("心跳年龄应在 0~1min，得到 %v", age)
	}

	// summary：院端凭证被拒
	req2, _ := http.NewRequest("GET", srv.URL+"/api/v1/usage/summary?tenant=hospital-A", nil)
	req2.Header.Set("Authorization", "Bearer tok-hospital-A")
	resp2, _ := http.DefaultClient.Do(req2)
	if resp2.StatusCode != 403 {
		t.Errorf("院端凭证访问汇总应 403，得到 %d", resp2.StatusCode)
	}
	_ = resp2.Body.Close()

	// summary：管理凭证聚合
	_ = s.SetToken("*", "*")
	req3, _ := http.NewRequest("GET", srv.URL+"/api/v1/usage/summary?tenant=hospital-A", nil)
	req3.Header.Set("Authorization", "Bearer *")
	resp3, _ := http.DefaultClient.Do(req3)
	defer func() { _ = resp3.Body.Close() }()
	if resp3.StatusCode != 200 {
		t.Fatalf("管理凭证汇总应 200，得到 %d", resp3.StatusCode)
	}
	var out struct {
		Items []struct {
			Tenant   string `json:"tenant"`
			Model    string `json:"model"`
			Events   int64  `json:"events"`
			Requests int64  `json:"requests"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp3.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || out.Items[0].Tenant != "hospital-A" || out.Items[0].Events != 1 || out.Items[0].Requests != 2 {
		t.Errorf("汇总错误: %+v", out.Items)
	}
	// 心跳查询：B 院从未心跳，不应可查
	if _, ok := s.HeartbeatAge("hospital-B"); ok {
		t.Error("B 院从未心跳，不应可查")
	}
	_ = store
}

// 健康检查。
func TestHealthz(t *testing.T) {
	s := newServer(t)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("healthz 应 200，得到 %d", resp.StatusCode)
	}
}

// Token 轮换：同租户绑新 token 后旧 token 立即失效。
func TestTokenRotation(t *testing.T) {
	s := newServer(t)
	_ = s.SetToken("old", "hospital-A")
	_ = s.SetToken("new", "hospital-A")
	if s.TenantOfToken("old") != "" {
		t.Error("轮换后旧 token 应失效")
	}
	if s.TenantOfToken("new") != "hospital-A" {
		t.Error("新 token 应生效")
	}
	s.RevokeToken("new")
	if s.TenantOfToken("new") != "" {
		t.Error("吊销后 token 应失效")
	}
}
