package detect

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeBin 在临时目录生成假命令并前置到 PATH，用于无卡环境测试解析逻辑。
func fakeBin(t *testing.T, name, out string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	script := "#!/bin/sh\n" + out + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("写假命令失败: %v", err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestNvidiaDetect_ParsesCSV(t *testing.T) {
	fakeBin(t, "nvidia-smi", `echo '0, GPU-aaaa, NVIDIA L4, 24000, 1200, 550.54.15, 8.9'
echo '1, GPU-bbbb, NVIDIA RTX 3090, 24576, 300, 550.54.15, 8.6'`)

	d := &nvidiaDetector{}
	gpus, err := d.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if len(gpus) != 2 {
		t.Fatalf("期望 2 张卡，得到 %d", len(gpus))
	}
	g0, g1 := gpus[0], gpus[1]
	if g0.Model != "NVIDIA L4" || g0.UUID != "GPU-aaaa" || g0.Vendor != "nvidia" {
		t.Errorf("卡 0 解析错误: %+v", g0)
	}
	if g0.VramTotalMB != 24000 || g0.VramUsedMB != 1200 {
		t.Errorf("卡 0 显存解析错误: total=%d used=%d", g0.VramTotalMB, g0.VramUsedMB)
	}
	if g0.DriverVersion != "550.54.15" || g0.ComputeCap != "8.9" {
		t.Errorf("卡 0 驱动/算力解析错误: %+v", g0)
	}
	if g1.Index != 1 || g1.Model != "NVIDIA RTX 3090" || g1.ComputeCap != "8.6" {
		t.Errorf("卡 1 解析错误: %+v", g1)
	}
}

func TestNvidiaDetect_IndexFallback(t *testing.T) {
	// 第二行 index 非数字 → 应回退用行号 1
	fakeBin(t, "nvidia-smi", `echo '0, GPU-aaaa, Card A, 100, 1, 1.0, 8.0'
echo '[N/A], GPU-bbbb, Card B, 100, 1, 1.0, 8.0'`)

	d := &nvidiaDetector{}
	gpus, err := d.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if len(gpus) != 2 {
		t.Fatalf("期望 2 张卡，得到 %d", len(gpus))
	}
	if gpus[1].Index != 1 {
		t.Errorf("index 回退失败: 期望 1，得到 %d", gpus[1].Index)
	}
}

func TestNvidiaDetect_MalformedLineSkipped(t *testing.T) {
	// 字段不足 7 的行应跳过，不能 panic
	fakeBin(t, "nvidia-smi", `echo '0, GPU-aaaa, Card A, 100'
echo '1, GPU-bbbb, Card B, 100, 1, 1.0, 8.0'`)

	d := &nvidiaDetector{}
	gpus, err := d.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if len(gpus) != 1 || gpus[0].Model != "Card B" {
		t.Errorf("畸形行处理错误: %+v", gpus)
	}
}

func TestAll_NoAccelerator(t *testing.T) {
	// 空 PATH：三个厂商的 CLI 都不可用
	t.Setenv("PATH", t.TempDir())
	ctx := context.Background()
	_, _, err := All(ctx)
	if err == nil {
		t.Fatal("无卡时应返回错误")
	}
	if !strings.Contains(err.Error(), "已尝试: nvidia, ascend, amd") {
		t.Errorf("错误信息应列出已尝试的厂商: %v", err)
	}
}

func TestAll_PicksNvidia(t *testing.T) {
	fakeBin(t, "nvidia-smi", `echo '0, GPU-aaaa, NVIDIA L4, 24000, 0, 550.54.15, 8.9'`)
	gpus, vendor, err := All(context.Background())
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if vendor != "nvidia" {
		t.Errorf("vendor: 期望 nvidia，得到 %s", vendor)
	}
	if len(gpus) != 1 || gpus[0].Model != "NVIDIA L4" {
		t.Errorf("卡列表错误: %+v", gpus)
	}
}

func TestAtoiSafe(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"24", 24},
		{" 12 ", 12},
		{"abc", 0},
		{"", 0},
	}
	for _, c := range cases {
		if got := atoiSafe(c.in); got != c.want {
			t.Errorf("atoiSafe(%q) = %d, 期望 %d", c.in, got, c.want)
		}
	}
}

func TestArch(t *testing.T) {
	if Arch() != runtime.GOARCH {
		t.Errorf("Arch() = %s, 期望 %s", Arch(), runtime.GOARCH)
	}
}
