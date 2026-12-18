// Package installer 实现院端安装器（PRD F-E09）。
//
// 规则：
//  1. 前置检查：OS、容器运行时、驱动、磁盘、NTP（复用 doctor，失败项带修复命令）
//  2. 交互式与静默两种模式（--silent 用命令行参数，交互式逐项提问）
//  3. 幂等：已存在的配置/目录自动跳过，可重跑
//  4. 失败自动回滚：只回滚本次安装新建的文件与目录
package installer

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"ai-stack/internal/config"
	"ai-stack/internal/netcheck"
)

// Options 安装参数。
type Options struct {
	DataDir   string // 数据目录（默认 /data/ai-stack）
	ConfigDir string // 配置目录（默认 /etc/ai-stack）
	TenantID  string // 租户（identity.yaml；云端签发值）
	Upstream  string // 引擎地址（gateway.yaml）
	Silent    bool   // 静默模式
	Stdin     io.Reader
	Stdout    io.Writer
	Systemd   bool // 写 systemd 单元（Linux + systemd 环境）
	// SkipPreflight 仅供测试与重跑场景
	SkipPreflight bool
}

// StepResult 单步结果。
type StepResult struct {
	Name   string `json:"name"`
	Action string `json:"action"` // created / skipped
	Path   string `json:"path,omitempty"`
}

// Result 安装结果。
type Result struct {
	Steps      []StepResult `json:"steps"`
	RolledBack bool         `json:"rolled_back"`
}

type installer struct {
	opts    Options
	created []string // 本次新建的路径（回滚用，后建先删）
	out     io.Writer
}

// Run 执行安装。
func Run(opts Options) (res *Result, retErr error) {
	if opts.DataDir == "" {
		opts.DataDir = "/data/ai-stack"
	}
	if opts.ConfigDir == "" {
		opts.ConfigDir = "/etc/ai-stack"
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if !opts.Silent && opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	in := &installer{opts: opts, out: opts.Stdout}

	// 失败回滚：删除本次新建的文件与目录（只删自己建的）
	defer func() {
		if retErr != nil {
			in.printf("✗ 安装失败：%v\n开始回滚…\n", retErr)
			for i := len(in.created) - 1; i >= 0; i-- {
				_ = os.RemoveAll(in.created[i])
			}
			if res != nil && len(in.created) > 0 {
				res.RolledBack = true
			}
			in.printf("✓ 已回滚全部本次新建内容（%d 项），系统保持安装前状态\n", len(in.created))
		}
	}()

	// 1. 前置检查
	if !opts.SkipPreflight {
		if err := in.preflight(); err != nil {
			return &Result{}, err
		}
	}

	// 2. 交互式收集缺失参数
	if !opts.Silent {
		if err := in.askMissing(); err != nil {
			return &Result{}, err
		}
	}
	if in.opts.TenantID == "" {
		return &Result{}, fmt.Errorf("缺少租户 ID（云端签发；静默模式请用 --tenant）")
	}
	opts = in.opts

	// 3. 安装步骤
	res = &Result{}
	if err := in.stepDir(&res.Steps, opts.DataDir); err != nil {
		return res, err
	}
	if err := in.stepDir(&res.Steps, opts.ConfigDir); err != nil {
		return res, err
	}
	if err := in.stepFile(&res.Steps, filepath.Join(opts.ConfigDir, "identity.yaml"),
		fmt.Sprintf("tenant:\n  id: %s\n", opts.TenantID)); err != nil {
		return res, err
	}
	if err := in.stepFile(&res.Steps, filepath.Join(opts.ConfigDir, "gateway.yaml"),
		gatewayYAML(opts)); err != nil {
		return res, err
	}
	if opts.Systemd {
		if err := in.stepFile(&res.Steps, "/etc/systemd/system/ai-stack-gateway.service",
			systemdUnit(opts)); err != nil {
			return res, err
		}
	}
	in.printf("✓ 安装完成（%d 步执行，%d 步已存在跳过）\n",
		countAction(res.Steps, "created"), countAction(res.Steps, "skipped"))
	in.printf("  下一步：ai-stack gateway --config %s/gateway.yaml\n", opts.ConfigDir)
	return res, nil
}

func (in *installer) printf(f string, a ...any) {
	fmt.Fprintf(in.out, f, a...)
}

// preflight 前置检查：OS/容器/主机四项。
func (in *installer) preflight() error {
	in.printf("== 前置检查 ==\n")

	// 容器运行时
	if _, err := execLookPath("docker"); err != nil {
		return fmt.Errorf("未找到容器运行时 docker；请先安装 Docker（离线包见部署 U 盘），再重跑安装器")
	}
	in.printf("  ✓ 容器运行时 docker\n")

	// 主机四项（驱动/显存/磁盘/NTP）+ 网络形态
	d := netcheck.New(&config.Network{Mode: config.NetworkIsolated}, nil)
	rep := d.Run(context.Background())
	failed := 0
	for _, c := range rep.Checks {
		if c.Passed {
			in.printf("  ✓ %s（%s）\n", c.Name, c.Detail)
		} else {
			in.printf("  ✗ %s：%s\n    修复：%s\n", c.Name, c.Detail, c.Fix)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("前置检查 %d 项未通过（见上方修复命令）；解决后重跑安装器", failed)
	}
	return nil
}

// askMissing 交互式补齐参数。
func (in *installer) askMissing() error {
	reader := bufio.NewReader(in.opts.Stdin)
	ask := func(prompt, def string) string {
		if def != "" {
			in.printf("%s [%s]：", prompt, def)
		} else {
			in.printf("%s：", prompt)
		}
		line, _ := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			return def
		}
		return line
	}
	if in.opts.TenantID == "" {
		in.opts.TenantID = ask("租户 ID（云端签发的 identity.yaml 值）", "")
	}
	if in.opts.Upstream == "" {
		in.opts.Upstream = ask("引擎地址（默认 http://127.0.0.1:8001）", "http://127.0.0.1:8001")
	} else if in.opts.Upstream == "-" {
		in.opts.Upstream = "http://127.0.0.1:8001"
	}
	return nil
}

// stepDir 建目录（幂等；已存在必须是目录，否则失败触发回滚）。
func (in *installer) stepDir(steps *[]StepResult, dir string) error {
	if st, err := os.Stat(dir); err == nil {
		if !st.IsDir() {
			return fmt.Errorf("路径 %s 已存在且不是目录，请移除后重跑", dir)
		}
		*steps = append(*steps, StepResult{Name: "目录 " + dir, Action: "skipped"})
		in.printf("  跳过（已存在）：目录 %s\n", dir)
		return nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建目录 %s: %w", dir, err)
	}
	in.created = append(in.created, dir)
	*steps = append(*steps, StepResult{Name: "目录 " + dir, Action: "created", Path: dir})
	in.printf("  ✓ 创建目录 %s\n", dir)
	return nil
}

// stepFile 写文件（幂等：存在即跳过；新建记录回滚；已存在路径若是目录则失败）。
func (in *installer) stepFile(steps *[]StepResult, path, content string) error {
	if st, err := os.Stat(path); err == nil {
		if st.IsDir() {
			return fmt.Errorf("路径 %s 已存在且是目录，请移除后重跑", path)
		}
		*steps = append(*steps, StepResult{Name: "配置 " + path, Action: "skipped"})
		in.printf("  跳过（已存在，保留现场配置）：%s\n", path)
		return nil
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		return fmt.Errorf("写配置 %s: %w", path, err)
	}
	in.created = append(in.created, path)
	*steps = append(*steps, StepResult{Name: "配置 " + path, Action: "created", Path: path})
	in.printf("  ✓ 写入配置 %s\n", path)
	return nil
}

func gatewayYAML(opts Options) string {
	up := opts.Upstream
	if up == "" {
		up = "http://127.0.0.1:8001"
	}
	return fmt.Sprintf(`# ai-stack 轻网关配置（安装器生成）
listen: ":8000"          # 对内 API 代理端口
status_listen: ":8100"   # 状态页端口（信息科浏览器访问）
upstream: "%s"
tenant_id: "%s"
usage_db: "%s/usage.db"
log_file: "%s/engine.log"
restart_cmd: "systemctl restart ai-stack-gateway"
keys: []                 # 由管理员按接入系统填写；每系统一条独立 Key：
# keys:
#   - key: "请粘贴云端分配的 Key"
#     name: "HIS"
#     rpm_limit: 60
`, up, opts.TenantID, opts.DataDir, opts.DataDir)
}

func systemdUnit(opts Options) string {
	return `[Unit]
Description=AI Stack Edge Gateway
After=network.target docker.service

[Service]
ExecStart=/usr/local/bin/ai-stack gateway --config ` + opts.ConfigDir + `/gateway.yaml
Restart=always
RestartSec=5
Environment=AI_STACK_DATA_DIR=` + opts.DataDir + `

[Install]
WantedBy=multi-user.target
`
}

func countAction(steps []StepResult, action string) int {
	n := 0
	for _, s := range steps {
		if s.Action == action {
			n++
		}
	}
	return n
}

var execLookPath = exec.LookPath
