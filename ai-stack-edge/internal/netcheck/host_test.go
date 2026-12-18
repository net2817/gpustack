package netcheck

import (
	"context"
	"strings"
	"testing"

	"ai-stack/internal/config"
)

func hostDoctor(cmd hostCmdFn, free hostFreeSpaceFn) *Doctor {
	d := New(&config.Network{Mode: config.NetworkIsolated}, nil)
	d.cmdFn = cmd
	d.freeFn = free
	return d
}

func find(checks []Check, name string) *Check {
	for i := range checks {
		if checks[i].Name == name {
			return &checks[i]
		}
	}
	return nil
}

func runHost(d *Doctor) []Check {
	return d.checkHost(context.Background())
}

// 驱动：正常、过低、缺失三分支。
func TestCheckDriver(t *testing.T) {
	ok := checkDriver(func(name string, args ...string) (string, error) {
		return "535.183.06", nil
	}, hostThresholds{})
	if !ok[0].Passed || !strings.Contains(ok[0].Detail, "535.183.06") {
		t.Errorf("535 驱动应通过: %+v", ok[0])
	}
	low := checkDriver(func(name string, args ...string) (string, error) {
		return "470.42.01", nil
	}, hostThresholds{})
	if low[0].Passed {
		t.Error("470 驱动应不通过")
	}
	if !strings.Contains(low[0].Fix, "升级 NVIDIA 驱动") {
		t.Errorf("失败项应给出具体修复命令: %s", low[0].Fix)
	}
	missing := checkDriver(func(name string, args ...string) (string, error) {
		return "", context.DeadlineExceeded
	}, hostThresholds{})
	if missing[0].Passed || !strings.Contains(missing[0].Fix, "lspci") {
		t.Errorf("驱动缺失应给修复命令: %+v", missing[0])
	}
}

// 显存：充足与不足。
func TestCheckVram(t *testing.T) {
	ok := checkVram(func(name string, args ...string) (string, error) {
		return "24576", nil
	}, hostThresholds{})
	if !ok[0].Passed {
		t.Errorf("24GB 应通过: %+v", ok[0])
	}
	small := checkVram(func(name string, args ...string) (string, error) {
		return "4096", nil
	}, hostThresholds{MinVramMB: 8 << 10})
	if small[0].Passed || !strings.Contains(small[0].Fix, "GPU") {
		t.Errorf("4GB 应不通过并给修复建议: %+v", small[0])
	}
}

// 磁盘：余量足、不足、目录缺失。
func TestCheckDisk(t *testing.T) {
	gb := func(n uint64) hostFreeSpaceFn {
		return func(dir string) (uint64, error) { return n << 30, nil }
	}
	ok := checkDisk(gb(120), hostThresholds{})
	if !ok[0].Passed {
		t.Errorf("120GB 应通过: %+v", ok[0])
	}
	low := checkDisk(gb(10), hostThresholds{})
	if low[0].Passed {
		t.Error("10GB 应不通过")
	}
	if !strings.Contains(low[0].Fix, "du -h") {
		t.Errorf("修复命令应具体: %s", low[0].Fix)
	}
	missing := checkDisk(func(dir string) (uint64, error) {
		return 0, context.DeadlineExceeded
	}, hostThresholds{})
	if missing[0].Passed || !strings.Contains(missing[0].Fix, "mkdir -p /data") {
		t.Errorf("目录缺失应给创建命令: %+v", missing[0])
	}
}

// NTP：已同步、未同步、非 systemd 回退。
func TestCheckNTP(t *testing.T) {
	ok := checkNTP(context.Background(), func(name string, args ...string) (string, error) {
		return "yes", nil
	})
	if !ok[0].Passed {
		t.Errorf("NTP yes 应通过: %+v", ok[0])
	}
	notSynced := checkNTP(context.Background(), func(name string, args ...string) (string, error) {
		return "no", nil
	})
	if notSynced[0].Passed || !strings.Contains(notSynced[0].Fix, "timedatectl set-ntp true") {
		t.Errorf("未同步应给修复命令: %+v", notSynced[0])
	}
	// timedatectl 失败 → 回退 ntpq 有星号
	fallback := checkNTP(context.Background(), func(name string, args ...string) (string, error) {
		if name == "timedatectl" {
			return "", context.DeadlineExceeded
		}
		return " remote           refid      st t when poll reach   delay   offset  jitter\n*ntp.hospital.local  .GPS.          1 u   32   64  377    0.412   -0.018   0.02", nil
	})
	if !fallback[0].Passed {
		t.Errorf("ntpq 回退应通过: %+v", fallback[0])
	}
}

// 集成：Run 汇总主机检查，任一失败则报告不通过。
func TestRunIncludesHostChecks(t *testing.T) {
	d := hostDoctor(func(name string, args ...string) (string, error) {
		switch {
		case name == "nvidia-smi":
			return "535.183.06", nil
		case name == "timedatectl":
			return "no", nil
		}
		return "", nil
	}, func(dir string) (uint64, error) { return 100 << 30, nil })
	r := d.Run(context.Background())
	var hasNTP bool
	for _, c := range r.Checks {
		if c.Name == "时间同步" {
			hasNTP = true
		}
	}
	if !hasNTP {
		t.Fatal("Run 应包含主机 NTP 检查")
	}
	if r.Passed {
		t.Error("NTP 未同步时报告不应通过")
	}
	// 显存检查需要 nvidia-smi memory.total —— 上面桩对 memory.total 返回空 → 失败亦可接受，只要不崩
}

// 全部通过场景。
func TestRunAllPassed(t *testing.T) {
	d := hostDoctor(func(name string, args ...string) (string, error) {
		switch {
		case strings.Contains(strings.Join(args, " "), "driver_version"):
			return "560.35.05", nil
		case strings.Contains(strings.Join(args, " "), "memory.total"):
			return "24576", nil
		case name == "timedatectl":
			return "yes", nil
		}
		return "", nil
	}, func(dir string) (uint64, error) { return 200 << 30, nil })
	r := d.Run(context.Background())
	if !r.Passed {
		for _, c := range r.Checks {
			if !c.Passed {
				t.Logf("未通过项: %s — %s", c.Name, c.Detail)
			}
		}
		t.Fatal("全部正常时报告应通过")
	}
}
