// Package detect 探测本机加速卡。
//
// 分层参考 GPUStack 的 gpustack/detectors/：每种厂商一个探测器，
// 上层只依赖 Detector 接口，新增厂商不改调用方。
package detect

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// GPU 单张卡的探测结果。
type GPU struct {
	Index        int    `json:"index"`
	UUID         string `json:"uuid"`
	Vendor       string `json:"vendor"`
	Model        string `json:"model"`
	VramTotalMB  int    `json:"vram_total_mb"`
	VramUsedMB   int    `json:"vram_used_mb"`
	ComputeCap   string `json:"compute_cap"`
	DriverVersion string `json:"driver_version"`
}

// Detector 厂商探测器接口。
type Detector interface {
	// Name 厂商标识：nvidia / amd / ascend
	Name() string
	// Available 本机是否有该厂商的卡
	Available(ctx context.Context) bool
	// Detect 探测所有卡
	Detect(ctx context.Context) ([]GPU, error)
}

// 探测器注册顺序。先 NVIDIA（最常见），再昇腾，再 AMD。
var detectors = []Detector{&nvidiaDetector{}, &ascendDetector{}, &amdDetector{}}

// 可注入的外部依赖，测试时替换以隔离真实硬件。
var (
	runCmdFn = runCmd
	lookPath = exec.LookPath
)

// All 探测本机全部加速卡，返回卡列表与所用厂商。
// 全部厂商都不可用时返回 ErrNoAccelerator。
func All(ctx context.Context) ([]GPU, string, error) {
	return allFrom(ctx, detectors)
}

// allFrom 按 registration 顺序逐个探测，供测试注入假探测器。
func allFrom(ctx context.Context, dets []Detector) ([]GPU, string, error) {
	var attempted []string
	for _, d := range dets {
		attempted = append(attempted, d.Name())
		if !d.Available(ctx) {
			continue
		}
		gpus, err := d.Detect(ctx)
		if err != nil {
			continue // 某厂商探测失败不影响尝试下一个
		}
		if len(gpus) > 0 {
			return gpus, d.Name(), nil
		}
	}
	return nil, "", fmt.Errorf("未检测到受支持的加速卡（已尝试: %s）；请确认驱动已安装", strings.Join(attempted, ", "))
}

// ---------- NVIDIA ----------

type nvidiaDetector struct{}

func (n *nvidiaDetector) Name() string { return "nvidia" }

func (n *nvidiaDetector) Available(ctx context.Context) bool {
	_, err := lookPath("nvidia-smi")
	return err == nil
}

// nvidiaSMIQuery 用 --query-gpu 一次取全部字段，比逐卡查询快。
const nvidiaSMIQuery = "--query-gpu=index,uuid,name,memory.total,memory.used,driver_version,compute_cap --format=csv,noheader,nounits"

func (n *nvidiaDetector) Detect(ctx context.Context) ([]GPU, error) {
	out, err := runCmdFn(ctx, "nvidia-smi", strings.Fields(nvidiaSMIQuery)...)
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi 执行失败: %w", err)
	}
	var gpus []GPU
	for i, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, ", ")
		if len(f) < 7 {
			continue
		}
		g := GPU{
			Index:  atoiSafe(f[0]),
			UUID:   strings.TrimSpace(f[1]),
			Vendor: "nvidia",
			Model:  strings.TrimSpace(f[2]),
		}
		g.VramTotalMB = atoiSafe(f[3])
		g.VramUsedMB = atoiSafe(f[4])
		g.DriverVersion = strings.TrimSpace(f[5])
		g.ComputeCap = strings.TrimSpace(f[6])
		if g.Index == 0 && i > 0 {
			g.Index = i // 容错：index 解析失败时用行号
		}
		gpus = append(gpus, g)
	}
	return gpus, nil
}

// ---------- Ascend（昇腾）----------

type ascendDetector struct{}

func (a *ascendDetector) Name() string { return "ascend" }

func (a *ascendDetector) Available(ctx context.Context) bool {
	_, err := lookPath("npu-smi")
	return err == nil
}

func (a *ascendDetector) Detect(ctx context.Context) ([]GPU, error) {
	out, err := runCmdFn(ctx, "npu-smi", "info")
	if err != nil {
		return nil, fmt.Errorf("npu-smi 执行失败: %w", err)
	}
	// npu-smi 输出为表格，按行解析型号与显存
	var gpus []GPU
	reModel := regexp.MustCompile(`^\s*\d+\s+\|.*\|\s*([0-9]+)\s*MB`)
	idx := 0
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "910") && !strings.Contains(line, "310") {
			continue
		}
		m := reModel.FindStringSubmatch(line)
		g := GPU{Index: idx, Vendor: "ascend", Model: strings.TrimSpace(line)}
		if len(m) > 1 {
			g.VramTotalMB, _ = strconv.Atoi(m[1])
		}
		gpus = append(gpus, g)
		idx++
	}
	return gpus, nil
}

// ---------- AMD ----------

type amdDetector struct{}

func (a *amdDetector) Name() string { return "amd" }

func (a *amdDetector) Available(ctx context.Context) bool {
	_, err := lookPath("rocm-smi")
	return err == nil
}

func (a *amdDetector) Detect(ctx context.Context) ([]GPU, error) {
	out, err := runCmdFn(ctx, "rocm-smi", "--showmeminfo", "vram", "--json")
	if err != nil {
		return nil, fmt.Errorf("rocm-smi 执行失败: %w", err)
	}
	var raw map[string]map[string]string
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, fmt.Errorf("rocm-smi 输出解析失败: %w", err)
	}
	var gpus []GPU
	for k, v := range raw {
		g := GPU{Vendor: "amd", Model: k}
		if mb, ok := v["VRAM Total Used (VRAM used)"]; ok {
			g.VramTotalMB = atoiSafe(strings.Fields(mb)[0])
		}
		gpus = append(gpus, g)
	}
	return gpus, nil
}

// ---------- 工具函数 ----------

func runCmd(ctx context.Context, name string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func atoiSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

// Arch 返回当前 CPU 架构，用于镜像匹配校验。
func Arch() string { return runtime.GOARCH }
