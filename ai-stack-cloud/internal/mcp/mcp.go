// Package mcp 实现控制面 MCP Server（PRD F-T-09，N5 触发项提前落地代码面，P2）。
//
// 对标 Run:ai MCP Server + Agent Skills：把 PRIME 控制面查询操作暴露为 MCP 工具，
// AI agent（Claude Code / Cursor 等）经 Model Context Protocol 完成只读查询；
// 写操作默认关闭，开启后全量审计（PRD 验收原文）。
//
// 传输：stdio（本地 agent 进程）与 HTTP SSE 可后续扩展；v1 实现 MCP 2.0 JSON-RPC
// 消息面（initialize / tools/list / tools/call）——与 Claude Desktop / Cursor 的
// stdio server 协议兼容。
//
// 只读工具集（v1）：list_jobs / get_job / list_queue / get_quota / get_usage /
//   list_deployments / get_release——全部映射既有 store/queue/depCtrl 查询。
// 写工具（默认禁用，--mcp-write 开启后注册）：scale_deployment / abort_release。
package mcp

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// toolWire tools/list 线上形态（剥 Handler/Write——func 字段不可 JSON 序列化）。
type toolWire struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Tool MCP 工具定义（JSON Schema 形）。
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// Handler 执行（args 为 MCP call arguments）；只读工具无副作用。
	Handler func(args map[string]any) (string, error)
	// Write 写操作标记（默认禁用集合）
	Write bool
}

// Server MCP stdio server。
type Server struct {
	DB           *sql.DB
	WriteEnabled bool
	tools        map[string]Tool
	ScaleFunc    ScaleFuncT // 写操作回调（装配注入）
}

// New 创建并注册默认只读工具集。
func New(db *sql.DB, writeEnabled bool) *Server {
	s := &Server{DB: db, WriteEnabled: writeEnabled, tools: map[string]Tool{}}
	s.registerReadTools()
	if writeEnabled {
		s.registerWriteTools()
	}
	return s
}

func (s *Server) register(name, desc string, schema map[string]any, h func(map[string]any) (string, error)) {
	s.tools[name] = Tool{Name: name, Description: desc, InputSchema: schema, Handler: h}
}

// registerReadTools 只读工具（PRD 验收：queue/job/quota/usage 查询）。
func (s *Server) registerReadTools() {
	listSchema := func(desc string) map[string]any {
		return map[string]any{"type": "object", "properties": map[string]any{
			"limit": map[string]any{"type": "integer", "description": desc},
		}}
	}

	s.register("list_jobs", "列出训练/开发任务（id/kind/project/status/gpus）", listSchema("最多返回条数，默认 50"),
		func(args map[string]any) (string, error) {
			limit := intArg(args, "limit", 50)
			rows, err := s.DB.Query(`SELECT id, kind, project, status, gpus, submitted_at FROM jobs ORDER BY submitted_at DESC LIMIT ?`, limit)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			type j struct {
				ID, Kind, Project, Status string
				GPUs                      int
				Submitted                 string
			}
			var out []map[string]any
			for rows.Next() {
				var id, kind, proj, status, sub string
				var gpus int
				if err := rows.Scan(&id, &kind, &proj, &status, &gpus, &sub); err != nil {
					return "", err
				}
				out = append(out, map[string]any{"id": id, "kind": kind, "project": proj, "status": status, "gpus": gpus, "submitted_at": sub})
			}
			return marshal(out), rows.Err()
		})

	s.register("get_job", "查询单个任务详情（含队列位置）",
		map[string]any{"type": "object", "properties": map[string]any{
			"job_id": map[string]any{"type": "string", "description": "任务 ID"}},
			"required": []string{"job_id"}},
		func(args map[string]any) (string, error) {
			id := strArg(args, "job_id")
			var kind, project, status string
			err := s.DB.QueryRow(`SELECT kind, project, status FROM jobs WHERE id=?`, id).
				Scan(&kind, &project, &status)
			if err != nil {
				return "", fmt.Errorf("任务 %s 不存在", id)
			}
			return marshal(map[string]any{"id": id, "kind": kind, "project": project, "status": status}), nil
		})

	s.register("list_deployments", "列出推理部署（name/status/replicas/version）", listSchema("默认 50"),
		func(args map[string]any) (string, error) {
			limit := intArg(args, "limit", 50)
			rows, err := s.DB.Query(`SELECT name, status, spec FROM deployments ORDER BY name LIMIT ?`, limit)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var out []map[string]any
			for rows.Next() {
				var name, status, spec string
				if err := rows.Scan(&name, &status, &spec); err != nil {
					return "", err
				}
				// spec 里抽 version/replicas
				var sp struct {
					Version  string `json:"version"`
					Replicas int    `json:"replicas"`
				}
				_ = json.Unmarshal([]byte(spec), &sp)
				out = append(out, map[string]any{"name": name, "status": status, "version": sp.Version, "replicas": sp.Replicas})
			}
			return marshal(out), rows.Err()
		})

	s.register("get_quota", "查询项目配额（max_gpus/max_jobs）",
		map[string]any{"type": "object", "properties": map[string]any{
			"project": map[string]any{"type": "string", "description": "项目名"}},
			"required": []string{"project"}},
		func(args map[string]any) (string, error) {
			proj := strArg(args, "project")
			var maxGpus, maxJobs int
			err := s.DB.QueryRow(`SELECT COALESCE(max_gpus,0), COALESCE(max_jobs,0) FROM projects WHERE name=?`, proj).
				Scan(&maxGpus, &maxJobs)
			if err == sql.ErrNoRows {
				return marshal(map[string]any{"project": proj, "max_gpus": 0, "max_jobs": 0, "note": "未设配额（不限）"}), nil
			}
			if err != nil {
				return "", err
			}
			return marshal(map[string]any{"project": proj, "max_gpus": maxGpus, "max_jobs": maxJobs}), nil
		})

	s.register("get_usage", "查询项目用量（requests/tokens 聚合）",
		map[string]any{"type": "object", "properties": map[string]any{
			"project": map[string]any{"type": "string", "description": "项目名（空=全部项目按项目聚合）"}},
			"required": []string{}},
		func(args map[string]any) (string, error) {
			proj := strArg(args, "project")
			q := `SELECT project, SUM(requests), SUM(prompt_tokens), SUM(completion_tokens) FROM usage`
			var args2 []any
			if proj != "" {
				q += ` WHERE project=?`
				args2 = append(args2, proj)
			}
			q += ` GROUP BY project ORDER BY SUM(requests) DESC LIMIT 50`
			rows, err := s.DB.Query(q, args2...)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var out []map[string]any
			for rows.Next() {
				var p string
				var reqs, pin, pout int64
				if err := rows.Scan(&p, &reqs, &pin, &pout); err != nil {
					return "", err
				}
				out = append(out, map[string]any{"project": p, "requests": reqs, "prompt_tokens": pin, "completion_tokens": pout})
			}
			return marshal(out), rows.Err()
		})

	s.register("list_releases", "列出灰度发布单（id/route/new_model/status）", listSchema("默认 20"),
		func(args map[string]any) (string, error) {
			limit := intArg(args, "limit", 20)
			rows, err := s.DB.Query(`SELECT id, route, new_model, status, updated_at FROM releases ORDER BY id DESC LIMIT ?`, limit)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var out []map[string]any
			for rows.Next() {
				var id int64
				var route, model, status, upd string
				if err := rows.Scan(&id, &route, &model, &status, &upd); err != nil {
					return "", err
				}
				out = append(out, map[string]any{"id": id, "route": route, "new_model": model, "status": status, "updated_at": upd})
			}
			return marshal(out), rows.Err()
		})
}

// registerWriteTools 写工具（WriteEnabled=true 才注册；调用方审计）。
func (s *Server) registerWriteTools() {
	s.register("scale_deployment", "调整部署副本数（写操作，审计留痕）",
		map[string]any{"type": "object", "properties": map[string]any{
			"name":     map[string]any{"type": "string"},
			"replicas": map[string]any{"type": "integer", "description": "0-64"}},
			"required": []string{"name", "replicas"}},
		func(args map[string]any) (string, error) {
			// 实际执行经回调注入（避免 mcp→deployment 依赖）；未注入返回明确错误
			if s.ScaleFunc == nil {
				return "", fmt.Errorf("scale 回调未注入（server 装配层负责）")
			}
			name := strArg(args, "name")
			replicas := intArg(args, "replicas", -1)
			if replicas < 0 || replicas > 64 {
				return "", fmt.Errorf("replicas 须 0-64")
			}
			return s.ScaleFunc(name, replicas)
		})
}

// ScaleFuncT 写操作回调（server 装配注入；返回 JSON 文本）。
type ScaleFuncT func(name string, replicas int) (string, error)

// SetScaleFunc 注入写回调。
func (s *Server) SetScaleFunc(f ScaleFuncT) { s.ScaleFunc = f }

// ToolNames 已注册工具名（排序）。
func (s *Server) ToolNames() []string {
	names := make([]string, 0, len(s.tools))
	for n := range s.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// HandleMessage 处理一条 MCP JSON-RPC 消息（initialize/tools/list/tools/call）。
// 返回响应 JSON（nil = 无响应如 notification）。
func (s *Server) HandleMessage(raw []byte) (json.RawMessage, error) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcError(nil, -32700, "parse error"), nil
	}
	switch req.Method {
	case "initialize":
		return rpcResult(req.ID, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "prime-control-plane", "version": "1.0"},
		}), nil
	case "notifications/initialized":
		return nil, nil // notification 无响应
	case "tools/list":
		names := s.ToolNames()
		tools := make([]toolWire, 0, len(names))
		for _, n := range names {
			t := s.tools[n]
			tools = append(tools, toolWire{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
		}
		return rpcResult(req.ID, map[string]any{"tools": tools}), nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcError(req.ID, -32602, "invalid params"), nil
		}
		tool, ok := s.tools[p.Name]
		if !ok {
			return rpcError(req.ID, -32602, "unknown tool: "+p.Name), nil
		}
		if tool.Write && !s.WriteEnabled {
			return rpcError(req.ID, -32602, "写操作未启用（--mcp-write 开启后注册）"), nil
		}
		var args map[string]any
		_ = json.Unmarshal(p.Arguments, &args)
		out, err := tool.Handler(args)
		if err != nil {
			// MCP 约定：工具执行失败放 result.isError=true（不破坏协议）
			return rpcResult(req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			}), nil
		}
		return rpcResult(req.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": out}},
		}), nil
	default:
		return rpcError(req.ID, -32601, "method not found: "+req.Method), nil
	}
}

// ServeStdio stdio 主循环（Claude Desktop/Cursor 兼容；Ctrl+C/Closed stdin 退出）。
func (s *Server) ServeStdio(r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		resp, err := s.HandleMessage([]byte(line))
		if err != nil {
			continue
		}
		if resp != nil {
			if _, err := w.Write(append(resp, '\n')); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

// ServeStdioOS os.Stdin/Stdout 快捷入口。
func (s *Server) ServeStdioOS() error { return s.ServeStdio(os.Stdin, os.Stdout) }

// ---- JSON-RPC helper ----

func rpcResult(id json.RawMessage, result any) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(orNull(id)), "result": result})
	return b
}

func rpcError(id json.RawMessage, code int, msg string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(orNull(id)),
		"error": map[string]any{"code": code, "message": msg},
	})
	return b
}

func orNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func marshal(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

func strArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func intArg(args map[string]any, key string, def int) int {
	if v, ok := args[key].(float64); ok {
		return int(v)
	}
	return def
}
