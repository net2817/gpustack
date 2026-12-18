// Package engine 实现推理引擎的生命周期管理（PRD F-E06）。
//
// 规则：
//  1. 启动前校验显存与镜像架构
//  2. 健康检查最长等 600s（大模型加载慢）
//  3. 异常退出自动重启，最多 3 次
//  4. 仍失败则标红告警（状态置 Failed）
//  5. 升级失败自动回滚到上一版本，旧服务不受影响
//
// 验收：杀掉引擎进程后 30s 内自动恢复；升级失败不影响服务。
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"ai-stack/internal/detect"
)

// Spec 引擎运行规格。
type Spec struct {
	Name           string   `json:"name"`              // 容器名
	Image          string   `json:"image"`             // 镜像引用
	Arch           string   `json:"arch"`              // 镜像架构 amd64/arm64
	Port           int      `json:"port"`              // 引擎 HTTP 端口
	Args           []string `json:"args"`              // 引擎启动参数
	VramRequiredMB int      `json:"vram_required_mb"`  // 显存需求
	HealthPath     string   `json:"health_path"`       // 健康检查路径，默认 /health
	Version        string   `json:"version"`           // 模型/引擎版本标识
}

// State 引擎状态机。
type State string

const (
	StateIdle       State = "idle"
	StateStarting   State = "starting"
	StateHealthy    State = "healthy"
	StateRestarting State = "restarting" // 异常退出后重启中
	StateFailed     State = "failed"     // 重启 3 次仍失败 → 标红告警
	StateUpgrading  State = "upgrading"
	StateRolledBack State = "rolled_back"
)

// Status 运行状态快照。
type Status struct {
	Name        string    `json:"name"`
	State       State     `json:"state"`
	Version     string    `json:"version"`
	Restarts    int       `json:"restarts"`
	LastVersion string    `json:"last_version,omitempty"`
	Message     string    `json:"message,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// 可注入的容器操作接口；生产用 DockerRunner，测试用假实现。
type Runner interface {
	// Run 启动容器，返回容器 ID。
	Run(ctx context.Context, spec Spec) (string, error)
	// Stop 停止并删除容器。
	Stop(ctx context.Context, name string) error
	// IsRunning 返回容器是否在运行；exited=true 表示已退出（含异常退出）。
	IsRunning(ctx context.Context, name string) (running bool, exited bool, err error)
}

// 可注入的 HTTP 健康探测；测试可替换。
var healthProbe = func(url string, timeout time.Duration) (int, error) {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}

// 可注入的显存查询；测试可替换。返回 全部卡的 (总量-已用) 之和。
var freeVramFn = realFreeVram

// 可注入的架构查询。
var archFn = detect.Arch

// Supervisor 引擎守护。
type Supervisor struct {
	mu sync.Mutex

	spec    Spec // 当前生效规格
	prev    *Spec // 升级前的上一版本（用于回滚）
	st      Status
	runner  Runner

	// PRD 参数
	HealthTimeout time.Duration // 健康检查最长等待，默认 600s
	PollInterval  time.Duration // 进程/健康轮询间隔
	MaxRestarts   int           // 最大自动重启次数，默认 3
}

// NewSupervisor 创建守护器。
func NewSupervisor(runner Runner) *Supervisor {
	return &Supervisor{
		runner:        runner,
		HealthTimeout: 600 * time.Second,
		PollInterval:  2 * time.Second,
		MaxRestarts:   3,
		st:            Status{State: StateIdle},
	}
}

// Status 当前状态。
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *Supervisor) setState(st State, msg string) {
	s.st.State = st
	s.st.Message = msg
	s.st.UpdatedAt = time.Now()
	if st != StateRestarting {
		// 保持 Restarts 不变
	}
}

// Precheck 启动前校验（PRD：显存与镜像架构）。
func (s *Supervisor) Precheck(ctx context.Context, spec Spec) error {
	if spec.Arch != "" && spec.Arch != archFn() {
		return fmt.Errorf("镜像架构不匹配: 镜像 %s，本机 %s；请使用与本机架构一致的镜像", spec.Arch, archFn())
	}
	free, err := freeVramFn(ctx)
	if err != nil {
		return fmt.Errorf("显存查询失败: %w", err)
	}
	if free < uint64(spec.VramRequiredMB) {
		return fmt.Errorf("显存不足: 需要 %d MiB，当前可用 %d MiB；请停止其他占用显存的任务或更换卡型", spec.VramRequiredMB, free)
	}
	return nil
}

// Start 启动引擎并等待健康。健康检查最长等 HealthTimeout（PRD 600s）。
// 超时视为启动失败：停止容器并置 Failed。
func (s *Supervisor) Start(ctx context.Context, spec Spec) error {
	s.mu.Lock()
	s.spec = spec
	s.st = Status{Name: spec.Name, Version: spec.Version, State: StateStarting, UpdatedAt: time.Now()}
	s.mu.Unlock()

	if err := s.Precheck(ctx, spec); err != nil {
		s.mu.Lock()
		s.setState(StateFailed, err.Error())
		s.mu.Unlock()
		return err
	}

	if _, err := s.runner.Run(ctx, spec); err != nil {
		s.mu.Lock()
		s.setState(StateFailed, fmt.Sprintf("容器启动失败: %v", err))
		s.mu.Unlock()
		return err
	}

	deadline := time.Now().Add(s.HealthTimeout)
	for {
		code, err := healthProbe(fmt.Sprintf("http://127.0.0.1:%d%s", spec.Port, spec.HealthPath), 5*time.Second)
		if err == nil && code >= 200 && code < 300 {
			s.mu.Lock()
			s.setState(StateHealthy, "")
			s.mu.Unlock()
			return nil
		}
		if time.Now().After(deadline) {
			_ = s.runner.Stop(ctx, spec.Name)
			s.mu.Lock()
			s.setState(StateFailed, fmt.Sprintf("健康检查超时（%v 引擎未就绪）", s.HealthTimeout))
			s.mu.Unlock()
			return fmt.Errorf("健康检查超时: %s 在 %v 内未就绪", spec.Name, s.HealthTimeout)
		}
		// 启动过程中容器退出 → 直接进入重启计数
		if running, exited, _ := s.runner.IsRunning(ctx, spec.Name); exited || !running {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.PollInterval):
		}
	}
	// 启动期退出按异常退出处理（计入重启）
	return s.recoverLoop(ctx)
}

// Watch 持续守护：异常退出自动重启最多 MaxRestarts 次，仍失败标红。
// PRD 验收：杀掉引擎进程后 30s 内自动恢复（轮询间隔默认 2s，检测+重启远小于 30s）。
func (s *Supervisor) Watch(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.PollInterval):
		}
		s.mu.Lock()
		st := s.st.State
		name := s.st.Name
		s.mu.Unlock()

		if st != StateHealthy {
			continue
		}
		running, _, err := s.runner.IsRunning(ctx, name)
		if err == nil && running {
			continue
		}
		// 异常退出 → 进入恢复循环
		_ = s.recoverLoop(ctx)
	}
}

// recoverLoop 重启循环：最多 MaxRestarts 次（默认 3），仍失败标红。
func (s *Supervisor) recoverLoop(ctx context.Context) error {
	s.mu.Lock()
	spec := s.spec
	restarts := s.st.Restarts
	s.mu.Unlock()

	for restarts < s.MaxRestarts {
		restarts++
		s.mu.Lock()
		s.st.Restarts = restarts
		s.setState(StateRestarting, fmt.Sprintf("第 %d/%d 次自动重启", restarts, s.MaxRestarts))
		s.mu.Unlock()

		_ = s.runner.Stop(ctx, spec.Name) // 清理残容器
		if _, err := s.runner.Run(ctx, spec); err != nil {
			s.mu.Lock()
			s.setState(StateRestarting, fmt.Sprintf("重启启动失败: %v", err))
			s.mu.Unlock()
			continue
		}
		// 等健康（恢复检查沿用同一超时）
		if s.waitHealthy(ctx, spec) {
			s.mu.Lock()
			s.setState(StateHealthy, fmt.Sprintf("第 %d 次重启后恢复", restarts))
			s.mu.Unlock()
			return nil
		}
	}
	s.mu.Lock()
	s.setState(StateFailed, fmt.Sprintf("连续 %d 次重启失败，已标红告警，需人工介入", s.MaxRestarts))
	s.mu.Unlock()
	return fmt.Errorf("引擎 %s 连续 %d 次重启失败", spec.Name, s.MaxRestarts)
}

// waitHealthy 等待健康端点就绪，受 HealthTimeout 约束；期间容器退出立即返回 false。
func (s *Supervisor) waitHealthy(ctx context.Context, spec Spec) bool {
	deadline := time.Now().Add(s.HealthTimeout)
	for time.Now().Before(deadline) {
		if code, err := healthProbe(fmt.Sprintf("http://127.0.0.1:%d%s", spec.Port, spec.HealthPath), 5*time.Second); err == nil && code >= 200 && code < 300 {
			return true
		}
		if running, exited, _ := s.runner.IsRunning(ctx, spec.Name); exited || !running {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(s.PollInterval):
		}
	}
	return false
}

// Upgrade 升级到新规格（PRD：升级失败自动回滚，旧服务不受影响）。
//
// 策略：新旧并存——先起新容器（健康检查通过），再停旧的；新容器失败则立即
// 停掉新容器并确认旧容器仍在服务，状态记 RolledBack。
func (s *Supervisor) Upgrade(ctx context.Context, next Spec) error {
	s.mu.Lock()
	if s.st.State != StateHealthy {
		prev := s.st.State
		s.mu.Unlock()
		return fmt.Errorf("当前状态 %s 不允许升级（须 healthy）", prev)
	}
	current := s.spec
	s.setState(StateUpgrading, fmt.Sprintf("升级中: %s → %s", current.Version, next.Version))
	s.mu.Unlock()

	// 新容器用独立名字，端口占用由调用方保证错开或复用（院端单实例惯例：复用端口需先停旧，
	// 但为满足"升级失败不影响服务"，先并存再切换）
	newSpec := next
	newSpec.Name = next.Name + "-new"

	if _, err := s.runner.Run(ctx, newSpec); err != nil {
		s.mu.Lock()
		s.prev = &current
		// 旧容器未被动过，服务未中断：状态回 healthy 并明确说明已回滚
		s.setState(StateHealthy, fmt.Sprintf("升级失败，已回滚保留 %s（服务未中断）: %v", current.Version, err))
		s.mu.Unlock()
		return fmt.Errorf("升级失败（已回滚，服务未中断）: 新版本容器启动失败: %w", err)
	}
	if s.waitHealthy(ctx, newSpec) {
		// 新版本健康 → 停旧 → 当前规格切换为新
		_ = s.runner.Stop(ctx, current.Name)
		s.mu.Lock()
		s.prev = &current
		s.spec = next
		s.st.Version = next.Version
		s.st.Name = next.Name
		s.setState(StateHealthy, fmt.Sprintf("已升级到 %s", next.Version))
		s.mu.Unlock()
		return nil
	}
	// 新版本健康检查失败 → 回滚：停新容器，确认旧容器仍在服务
	_ = s.runner.Stop(ctx, newSpec.Name)
	running, _, _ := s.runner.IsRunning(ctx, current.Name)
	if !running {
		// 旧容器意外不在（被误停）→ 按上一版本重新拉起
		_, _ = s.runner.Run(ctx, current)
		if s.waitHealthy(ctx, current) {
			s.mu.Lock()
			s.setState(StateHealthy, fmt.Sprintf("升级失败，旧版本 %s 已恢复服务", current.Version))
			s.mu.Unlock()
			return fmt.Errorf("升级失败（已回滚并恢复旧版本）: %s 健康检查未通过", next.Version)
		}
		s.mu.Lock()
		s.setState(StateFailed, "升级失败且回滚启动失败，需人工介入")
		s.mu.Unlock()
		return fmt.Errorf("升级失败且回滚失败: %s 未通过健康检查，旧版本无法恢复", next.Version)
	}
	s.mu.Lock()
	s.setState(StateHealthy, fmt.Sprintf("升级失败，已回滚到 %s，服务未中断", current.Version))
	s.mu.Unlock()
	return fmt.Errorf("升级失败（已回滚，服务未中断）: %s 健康检查未通过", next.Version)
}

// ---------- Docker 实现 ----------

// DockerRunner 基于 docker CLI 的实现（院端无 K8s，docker 是标准运行时）。
type DockerRunner struct {
	// GPUArgs 传给 docker run 的 GPU 参数，如 "--gpus all"（按卡型自适应生成）。
	GPUArgs []string
}

func (d *DockerRunner) Run(ctx context.Context, spec Spec) (string, error) {
	args := []string{"run", "-d", "--name", spec.Name, "--restart", "no"}
	args = append(args, d.GPUArgs...)
	args = append(args, "-p", fmt.Sprintf("%d:%d", spec.Port, spec.Port))
	args = append(args, spec.Image)
	args = append(args, spec.Args...)
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func (d *DockerRunner) Stop(ctx context.Context, name string) error {
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", name).Run()
	return nil
}

func (d *DockerRunner) IsRunning(ctx context.Context, name string) (bool, bool, error) {
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f",
		"{{.State.Running}} {{.State.ExitCode}}", name).Output()
	if err != nil {
		return false, false, err // 容器不存在
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) < 2 {
		return false, true, nil
	}
	return fields[0] == "true", fields[0] != "true", nil
}

// realFreeVram 通过 detect 包查询可用显存总和。
func realFreeVram(ctx context.Context) (uint64, error) {
	gpus, _, err := detect.All(ctx)
	if err != nil {
		return 0, err
	}
	var total uint64
	for _, g := range gpus {
		if g.VramTotalMB > g.VramUsedMB {
			total += uint64(g.VramTotalMB - g.VramUsedMB)
		}
	}
	return total, nil
}

// StatusJSON 状态导出（供状态页 F-E08 使用）。
func (s *Supervisor) StatusJSON() []byte {
	b, _ := json.Marshal(s.Status())
	return b
}
