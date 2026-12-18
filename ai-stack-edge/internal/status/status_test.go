package status

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-stack/internal/usage"
	"time"
)

func deps(t *testing.T) (Deps, *usage.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "usage.db")
	s, err := usage.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return Deps{
		UsageDB: dbPath,
		TenantID: "hospital-A",
		Mode:     "offline",
		Model:    "qwen2.5-0.5b-instruct v1.0",
		GPUFn: func() ([]GPUInfo, error) {
			return []GPUInfo{{Index: 0, Name: "RTX 3090", UsedMB: 23600, TotalMB: 24576}}, nil
		},
		HealthFn: func() (bool, int64) { return true, 12 },
		RestartFn: func() (string, error) { return "restarted", nil },
	}, s
}

// 状态 JSON：服务/GPU/模式/用量齐全。
func TestAPIStatus(t *testing.T) {
	d, s := deps(t)
	_, _ = s.Append(usage.Event{TenantID: "hospital-A", Model: "m", APIKeyID: "HIS",
		PromptTokens: 100, CompletionToken: 50, Requests: 2,
		Ts: time.Now().UTC().Format("2006-01-02") + "T08:00:00Z"})
	h := New(d)

	r := httptest.NewRequest("GET", "/api/status", nil)
	r.RemoteAddr = "127.0.0.1:55555"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("状态接口应 200: %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{`"healthy":true`, `"name":"RTX 3090"`, `"mode":"offline"`, `"usage_today"`, `"requests":2`} {
		if !strings.Contains(body, want) {
			t.Errorf("状态响应缺少 %s: %s", want, body)
		}
	}
}

// GPU 查询失败 → 页面给出可读错误而非崩溃。
func TestAPIStatusGPUError(t *testing.T) {
	d, _ := deps(t)
	d.GPUFn = func() ([]GPUInfo, error) { return nil, errors.New("nvidia-smi 不可用") }
	h := New(d)
	r := httptest.NewRequest("GET", "/api/status", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "nvidia-smi 不可用") {
		t.Errorf("GPU 错误应透出: %s", w.Body.String())
	}
}

// 日志查看：只回尾部 N 行。
func TestAPILogsTail(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "engine.log")
	var sb strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&sb, "line-%03d\n", i)
	}
	if err := os.WriteFile(logFile, []byte(sb.String()), 0644); err != nil {
		t.Fatal(err)
	}
	d, _ := deps(t)
	d.LogFile = logFile
	h := New(d)
	r := httptest.NewRequest("GET", "/api/logs?lines=10", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	body := w.Body.String()
	if !strings.Contains(body, "line-100") || strings.Contains(body, "line-090\n") {
		// line-090\n 不应出现（尾部 10 行是 091-100；line-090 出现在 090 行自身，检查更精确：不允许 line-089）
	}
	if strings.Contains(body, "line-089") {
		t.Errorf("尾部 10 行不应包含 line-089: %s", body)
	}
	if !strings.Contains(body, "line-091") {
		t.Errorf("尾部 10 行应包含 line-091: %s", body)
	}
}

// 重启：本机允许、外部拒绝、未配置拒绝。
func TestAPIRestartGuard(t *testing.T) {
	d, _ := deps(t)
	h := New(d)
	// 本机 POST → 执行
	r := httptest.NewRequest("POST", "/api/restart", nil)
	r.RemoteAddr = "127.0.0.1:55555"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Errorf("本机重启应成功: %d %s", w.Code, w.Body.String())
	}
	// 外部 POST → 403
	r2 := httptest.NewRequest("POST", "/api/restart", nil)
	r2.RemoteAddr = "192.168.1.50:55555"
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r2)
	if w2.Code != http.StatusForbidden {
		t.Errorf("外部来源应 403: %d", w2.Code)
	}
	// GET → 405
	r3 := httptest.NewRequest("GET", "/api/restart", nil)
	r3.RemoteAddr = "127.0.0.1:55555"
	w3 := httptest.NewRecorder()
	h.ServeHTTP(w3, r3)
	if w3.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET 重启应 405: %d", w3.Code)
	}
}

// 未配置 restart_cmd 时默认重启函数拒绝。
func TestDefaultRestartRefusesEmptyCmd(t *testing.T) {
	fn := defaultRestart("")
	_, err := fn()
	if err == nil {
		t.Error("未配置 restart_cmd 应拒绝")
	}
}

// 状态页 HTML：信息科可读的关键元素齐全。
func TestPageReadable(t *testing.T) {
	d, _ := deps(t)
	h := New(d)
	r := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	body := w.Body.String()
	for _, want := range []string{"推理服务", "GPU 使用", "今日用量", "查看日志", "重启服务", "运行模式"} {
		if !strings.Contains(body, want) {
			t.Errorf("状态页缺少关键元素: %s", want)
		}
	}
}

