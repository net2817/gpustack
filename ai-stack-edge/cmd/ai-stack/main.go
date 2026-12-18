// Command ai-stack 是院端运行时的统一入口。
//
// 子命令：
//   doctor    网络与前置环境诊断（信息科排障第一站）
//   detect    探测本机加速卡并输出卡型能力
//   plan      根据卡型与模型需求生成引擎启动参数
//   import    从 U 盘导入离线包（逐文件校验、分卷合并、按厂商分包、幂等）
//   version   版本信息
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"ai-stack/internal/config"
	"ai-stack/internal/detect"
	"ai-stack/internal/netcheck"
	"ai-stack/internal/profile"
)

const (
	flagConfigDir = "/etc/ai-stack"
	version       = "0.1.0-dev"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var err error
	switch os.Args[1] {
	case "doctor":
		err = cmdDoctor(ctx)
	case "detect":
		err = cmdDetect(ctx)
	case "plan":
		err = cmdPlan(ctx)
	case "import":
		err = cmdImport(os.Args[2:])
	case "engine":
		err = cmdEngine(os.Args[2:])
	case "usage":
		err = cmdUsage(os.Args[2:])
	case "agent":
		err = cmdAgent(os.Args[2:])
	case "install":
		err = cmdInstall(os.Args[2:])
	case "gateway":
		err = cmdGateway(os.Args[2:])
	case "pkgbuild":
		err = cmdPkgbuild(os.Args[2:])
	case "cloudserve":
		err = cmdCloudserve(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("ai-stack %s (%s/%s)\n", version, goos(), goarch())
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`ai-stack — 院端推理运行时

用法: ai-stack <命令> [选项]

命令:
  doctor    诊断网络与前置环境（输出人类可读结果与修复建议）
  detect    探测本机 GPU，输出卡型与能力
  plan      校验模型与卡型兼容性，生成引擎启动参数
  import    从 U 盘导入离线包
            --vendor <厂商>   只导入指定厂商子树
  usage     用量查看与导出
            status            查看待上报条数
            export            按租户导出 CSV
  install   院端安装器（交互/静默，幂等可重跑，失败回滚）
  agent     节点代理（GPU 状态上报云端）
  gateway   轻网关 + 状态页（E07/E08）
  pkgbuild  构建云端离线包（与 import 共用清单，构建后自校验）
  cloudserve 云端用量接收服务（batch/heartbeat/summary，Bearer 凭证）
  version   显示版本

选项:
  --config-dir <路径>   配置目录，默认 /etc/ai-stack
  --json                输出 JSON（便于脚本处理）
`)
}

// configDir 读取 --config-dir 参数。
func configDir() string {
	for i, a := range os.Args {
		if a == "--config-dir" && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return flagConfigDir
}

func hasJSON() bool {
	for _, a := range os.Args {
		if a == "--json" {
			return true
		}
	}
	return false
}

// ---------- doctor ----------

func cmdDoctor(ctx context.Context) error {
	dir := configDir()

	// 先加载 cloud（endpoint 是硬要求），再取 network 段
	cloud, err := config.LoadCloud(dir + "/cloud.yaml")
	if err != nil {
		return err
	}
	net, err := config.LoadNetwork(dir + "/cloud.yaml")
	if err != nil {
		return err
	}

	rep := netcheck.New(net, cloud).Run(ctx)
	if hasJSON() {
		out, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(out))
	} else {
		fmt.Print(rep.FormatHuman())
	}
	if !rep.Passed {
		os.Exit(1)
	}
	return nil
}

// ---------- detect ----------

func cmdDetect(ctx context.Context) error {
	gpus, vendor, err := detect.All(ctx)
	if err != nil {
		return err
	}
	dir := configDir()
	profs, _ := config.LoadProfiles(dir + "/gpu_profiles.yaml")
	finder := profile.New(profs)

	type cardOut struct {
		detect.GPU
		Matched bool   `json:"matched"`
		Role    string `json:"role"`
		Engine  string `json:"engine"`
		Quant   string `json:"quantization"`
		MaxLen  int    `json:"max_model_len"`
		Note    string `json:"note,omitempty"`
	}
	var cards []cardOut
	for _, g := range gpus {
		m := finder.Find(g)
		c := cardOut{
			GPU: g, Matched: m.Matched,
			Role: m.Profile.Role, Engine: m.Profile.Engine.Preferred,
			Quant: m.Profile.Defaults.Quantization, MaxLen: m.Profile.Defaults.MaxModelLen,
		}
		if !m.Matched {
			c.Note = "卡型未登记，使用保守配置"
		}
		cards = append(cards, c)
	}

	if hasJSON() {
		out, _ := json.MarshalIndent(map[string]any{
			"vendor": vendor, "arch": detect.Arch(), "gpus": cards,
		}, "", "  ")
		fmt.Println(string(out))
		return nil
	}

	fmt.Printf("厂商: %s   架构: %s   卡数: %d\n\n", vendor, detect.Arch(), len(cards))
	for _, c := range cards {
		fmt.Printf("GPU %d  %s  %d MB  驱动 %s  算力 %s\n",
			c.Index, c.Model, c.VramTotalMB, orDash(c.DriverVersion), orDash(c.ComputeCap))
		fmt.Printf("      角色 %s   引擎 %s   量化 %s   上下文 %d\n",
			orDash(c.Role), orDash(c.Engine), orDash(c.Quant), c.MaxLen)
		if c.Note != "" {
			fmt.Printf("      ! %s\n", c.Note)
		}
	}
	return nil
}

// ---------- plan ----------

func cmdPlan(ctx context.Context) error {
	dir := configDir()
	// 演示用：从命令行读模型需求；正式版从模型包 manifest.json 读取
	spec := profile.ModelSpec{
		Name: "demo-model", MinVramGB: 20, Quantization: "fp8", MaxModelLen: 32768,
	}
	for i, a := range os.Args {
		switch a {
		case "--model":
			if i+1 < len(os.Args) {
				spec.Name = os.Args[i+1]
			}
		case "--min-vram":
			if i+1 < len(os.Args) {
				fmt.Sscanf(os.Args[i+1], "%d", &spec.MinVramGB)
			}
		case "--quant":
			if i+1 < len(os.Args) {
				spec.Quantization = os.Args[i+1]
			}
		}
	}

	gpus, _, err := detect.All(ctx)
	if err != nil {
		return err
	}
	profs, _ := config.LoadProfiles(dir + "/gpu_profiles.yaml")
	finder := profile.New(profs)

	m := finder.Find(gpus[0])
	plan, err := m.Resolve(spec)
	if err != nil {
		return err
	}

	if hasJSON() {
		out, _ := json.MarshalIndent(plan, "", "  ")
		fmt.Println(string(out))
		return nil
	}
	fmt.Printf("卡型: %s (%d GB)   引擎: %s\n", gpus[0].Model, m.Profile.VramGB, plan.Engine)
	fmt.Printf("量化: %s   上下文: %d\n", plan.Quantization, plan.MaxModelLen)
	if len(plan.Notes) > 0 {
		fmt.Println("\n提示:")
		for _, n := range plan.Notes {
			fmt.Printf("  - %s\n", n)
		}
	}
	fmt.Printf("\n启动参数:\n  %s\n", joinArgs(plan.Args))
	return nil
}

func joinArgs(a []string) string {
	out := ""
	for i, s := range a {
		if i%2 == 1 {
			out += s + " "
		} else {
			out += s + " "
		}
	}
	return out
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func goos() string { return envOr("GOOS", "darwin") }
func goarch() string {
	a := os.Getenv("GOARCH")
	if a == "" {
		return "arm64"
	}
	return a
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
