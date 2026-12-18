// Package status 实现只读状态页（PRD F-E08）。
//
// 规则：
//  1. 展示：服务状态、GPU 使用、模型版本、模式、用量
//  2. 一键查看日志、重启服务（重启命令在配置中声明；仅限本机来源访问）
//  3. 浏览器访问本机端口，无需额外安装（纯内联 HTML，无外部资源）
package status

import (
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"ai-stack/internal/usage"
)

// Deps 状态页数据来源（均可注入，便于测试）。
type Deps struct {
	TenantID  string
	Mode      string // online / offline
	Model     string // 模型名与版本
	Upstream  string // 引擎健康地址（空 = 不探测）
	UsageDB   string
	LogFile   string
	RestartCmd string

	// 可注入
	GPUFn     func() ([]GPUInfo, error) // 默认 nvidia-smi
	HealthFn  func() (bool, int64)      // 默认探测 Upstream /health
	NowFn     func() time.Time
	RestartFn func() (string, error) // 默认执行 RestartCmd
}

// GPUInfo 单卡用量。
type GPUInfo struct {
	Index   int    `json:"index"`
	Name    string `json:"name"`
	UsedMB  int64  `json:"used_mb"`
	TotalMB int64  `json:"total_mb"`
}

// Handler 状态页。
type Handler struct {
	deps Deps
}

// New 创建 Handler 并补齐默认实现。
func New(deps Deps) *Handler {
	if deps.GPUFn == nil {
		deps.GPUFn = queryNvidiaSMI
	}
	if deps.HealthFn == nil {
		deps.HealthFn = defaultHealth(deps.Upstream)
	}
	if deps.NowFn == nil {
		deps.NowFn = time.Now
	}
	if deps.RestartFn == nil {
		deps.RestartFn = defaultRestart(deps.RestartCmd)
	}
	return &Handler{deps: deps}
}

// ServeHTTP 路由。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/":
		page(w)
	case "/api/status":
		h.apiStatus(w, r)
	case "/api/logs":
		h.apiLogs(w, r)
	case "/api/restart":
		h.apiRestart(w, r)
	default:
		http.NotFound(w, r)
	}
}

// queryNvidiaSMI 默认 GPU 查询。
func queryNvidiaSMI() ([]GPUInfo, error) {
	out, err := exec.Command("nvidia-smi",
		"--query-gpu=index,name,memory.used,memory.total", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, err
	}
	var cards []GPUInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Split(line, ", ")
		if len(fields) != 4 {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimSpace(fields[0]))
		used, _ := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		total, _ := strconv.ParseInt(strings.TrimSpace(fields[3]), 10, 64)
		cards = append(cards, GPUInfo{Index: idx, Name: strings.TrimSpace(fields[1]), UsedMB: used, TotalMB: total})
	}
	return cards, nil
}

// defaultHealth 探测上游健康端点。
func defaultHealth(upstream string) func() (bool, int64) {
	return func() (bool, int64) {
		if upstream == "" {
			return false, 0
		}
		client := &http.Client{Timeout: 3 * time.Second}
		start := time.Now()
		resp, err := client.Get(strings.TrimRight(upstream, "/") + "/health")
		if err != nil {
			return false, 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode < 500, time.Since(start).Milliseconds()
	}
}

// defaultRestart 执行重启命令。
func defaultRestart(cmd string) func() (string, error) {
	return func() (string, error) {
		if cmd == "" {
			return "", fmt.Errorf("未配置 restart_cmd，禁止重启")
		}
		out, err := exec.Command("bash", "-c", cmd).CombinedOutput()
		return string(out), err
	}
}

func (h *Handler) apiStatus(w http.ResponseWriter, _ *http.Request) {
	healthy, latency := h.deps.HealthFn()
	cards, gpuErr := h.deps.GPUFn()
	resp := map[string]any{
		"ts":       h.deps.NowFn().Format("2006-01-02 15:04:05"),
		"tenant":   h.deps.TenantID,
		"mode":     h.deps.Mode,
		"model":    h.deps.Model,
		"service":  map[string]any{"healthy": healthy, "latency_ms": latency},
		"gpu_used": cards,
	}
	if gpuErr != nil {
		resp["gpu_error"] = gpuErr.Error()
	}
	if h.deps.UsageDB != "" {
		if s, err := usage.OpenStore(h.deps.UsageDB); err == nil {
			events, _ := s.ByTenant(h.deps.TenantID)
			var reqs, prompt, completion int64
			today := h.deps.NowFn().Format("2006-01-02")
			for _, e := range events {
				if strings.HasPrefix(e.Ts, today) {
					reqs += e.Requests
					prompt += e.PromptTokens
					completion += e.CompletionToken
				}
			}
			_ = s.Close()
			resp["usage_today"] = map[string]any{
				"requests": reqs, "prompt_tokens": prompt, "completion_tokens": completion,
			}
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *Handler) apiLogs(w http.ResponseWriter, r *http.Request) {
	lines := 50
	if v := r.URL.Query().Get("lines"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			lines = n
		}
	}
	raw, err := os.ReadFile(h.deps.LogFile)
	if err != nil {
		http.Error(w, "读取日志失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	all := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(strings.Join(all, "\n")))
}

func (h *Handler) apiRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || (!strings.HasPrefix(host, "127.") && host != "::1" && host != "[::1]") {
		http.Error(w, "重启仅允许从本机发起（安全限制）", http.StatusForbidden)
		return
	}
	out, err := h.deps.RestartFn()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "output": out, "error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "output": out})
}

// page 渲染状态页（内联样式，中文，信息科无培训可读）。
func page(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	const t = `<!doctype html>
<html lang="zh"><head><meta charset="utf-8">
<title>算力平台 · 运行状态</title>
<meta http-equiv="refresh" content="10">
<style>
body{font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;margin:0;background:#f5f7fa;color:#1f2937}
.wrap{max-width:860px;margin:0 auto;padding:24px}
h1{font-size:20px;margin:0 0 4px} .sub{color:#6b7280;font-size:13px;margin-bottom:20px}
.card{background:#fff;border:1px solid #e5e7eb;border-radius:10px;padding:16px 20px;margin-bottom:14px}
.row{display:flex;gap:24px;flex-wrap:wrap} .item{min-width:160px}
.k{color:#6b7280;font-size:12px} .v{font-size:16px;font-weight:600;margin-top:2px}
.ok{color:#059669}.bad{color:#dc2626}
pre{background:#0f172a;color:#e2e8f0;padding:12px;border-radius:8px;font-size:12px;overflow:auto;max-height:320px;white-space:pre-wrap}
button{padding:6px 14px;border-radius:6px;border:1px solid #d1d5db;background:#fff;cursor:pointer;font-size:13px}
button.primary{background:#2563eb;color:#fff;border-color:#2563eb}
#log{display:none;margin-top:10px}
td,th{padding:4px 10px;font-size:13px;text-align:left}
</style></head><body><div class="wrap">
<h1>算力平台 · 运行状态</h1>
<div class="sub">页面每 10 秒自动刷新 · 数据为只读展示</div>
<div class="card"><div class="row">
  <div class="item"><div class="k">推理服务</div><div class="v" id="svc">加载中…</div></div>
  <div class="item"><div class="k">运行模式</div><div class="v" id="mode">—</div></div>
  <div class="item"><div class="k">模型 / 版本</div><div class="v" id="model">—</div></div>
  <div class="item"><div class="k">租户</div><div class="v" id="tenant">—</div></div>
</div></div>
<div class="card"><div class="k" style="margin-bottom:8px">GPU 使用</div><div id="gpu">加载中…</div></div>
<div class="card"><div class="k" style="margin-bottom:8px">今日用量</div><div class="row" id="usage">加载中…</div></div>
<div class="card">
  <button onclick="showLog()">查看日志（尾部 50 行）</button>
  <button class="primary" onclick="restart()">重启服务</button>
  <div id="log"><pre id="logtext"></pre></div>
</div>
<script>
async function load(){
  const r = await fetch('/api/status'); const d = await r.json();
  const svc=document.getElementById('svc');
  if(d.service && d.service.healthy){svc.innerHTML='<span class="ok">● 正常</span>（'+d.service.latency_ms+'ms）';}
  else{svc.innerHTML='<span class="bad">● 异常</span>';}
  document.getElementById('mode').textContent=d.mode==='online'?'在线':'离线';
  document.getElementById('model').textContent=d.model||'—';
  document.getElementById('tenant').textContent=d.tenant||'—';
  let g='<table><tr><th>#</th><th>卡型</th><th>已用</th><th>总量</th><th>占用</th></tr>';
  (d.gpu_used||[]).forEach(c=>{const p=c.total_mb?Math.round(c.used_mb*100/c.total_mb):0;
    g+='<tr><td>'+c.index+'</td><td>'+c.name+'</td><td>'+c.used_mb+' MB</td><td>'+c.total_mb+' MB</td><td>'+p+'%</td></tr>';});
  if(d.gpu_error){g+='<tr><td colspan=5 class="bad">GPU 查询失败：'+(d.gpu_error||'')+'</td></tr>';}
  document.getElementById('gpu').innerHTML=g+'</table>';
  const u=d.usage_today||{};
  document.getElementById('usage').innerHTML=
   '<div class="item"><div class="k">请求数</div><div class="v">'+(u.requests||0)+'</div></div>'+
   '<div class="item"><div class="k">输入 Token</div><div class="v">'+(u.prompt_tokens||0)+'</div></div>'+
   '<div class="item"><div class="k">输出 Token</div><div class="v">'+(u.completion_tokens||0)+'</div></div>';
}
function showLog(){
  const box=document.getElementById('log');
  if(box.style.display==='block'){box.style.display='none';return;}
  fetch('/api/logs?lines=50').then(r=>r.text()).then(t=>{
    document.getElementById('logtext').textContent=t||'（日志为空）';
    box.style.display='block';});
}
async function restart(){
  if(!confirm('确认重启推理服务？期间请求将失败。'))return;
  const r=await fetch('/api/restart',{method:'POST'});
  const d=await r.json();
  alert(d.ok?'重启完成':'重启失败：'+(d.error||'')+'\n'+(d.output||''));
}
load();
</script></div></body></html>`
	_, _ = w.Write([]byte(t))
}

var _ = html.EscapeString
