// host.go 实现主机环境诊断（PRD F-E05 需求点 2）：驱动版本、显存、磁盘、NTP。
// 每个失败项给出具体修复命令（需求点 3），而非错误码。
package netcheck

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// hostCmdFn 可注入的命令执行器（测试）。
type hostCmdFn func(name string, args ...string) (string, error)

func defaultHostCmd(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		// 带上 stderr 便于排障
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return string(out), fmt.Errorf("%v: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	return strings.TrimSpace(string(out)), nil
}

// hostFreeSpaceFn 可注入的磁盘余量查询（测试）。
type hostFreeSpaceFn func(dir string) (uint64, error)

func defaultHostFreeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// hostThresholds 诊断阈值（0 = 用默认）。
type hostThresholds struct {
	MinDiskGB      float64 // /data 余量下限
	MinVramMB      int64   // 总显存下限
	MinDriverMajor int     // 驱动主版本下限
	DataDir        string  // 磁盘检查目录
}

func (t hostThresholds) diskGB() float64 {
	if t.MinDiskGB > 0 {
		return t.MinDiskGB
	}
	return 50
}

func (t hostThresholds) vramMB() int64 {
	if t.MinVramMB > 0 {
		return t.MinVramMB
	}
	return 8 << 10 // 8 GiB
}

func (t hostThresholds) driverMajor() int {
	if t.MinDriverMajor > 0 {
		return t.MinDriverMajor
	}
	return 535
}

func (t hostThresholds) dataDir() string {
	if t.DataDir != "" {
		return t.DataDir
	}
	return "/data"
}

// checkHost 主机环境四项检查（E05）。
func (d *Doctor) checkHost(ctx context.Context) []Check {
	th := hostThresholds{
		MinDiskGB: d.MinDiskGB, MinVramMB: d.MinVramMB,
		MinDriverMajor: d.MinDriverMajor, DataDir: d.DataDir,
	}
	var checks []Check
	checks = append(checks, checkDriver(d.cmdFn, th)...)
	checks = append(checks, checkVram(d.cmdFn, th)...)
	checks = append(checks, checkDisk(d.freeFn, th)...)
	checks = append(checks, checkNTP(ctx, d.cmdFn)...)
	return checks
}

// checkDriver 驱动版本检查。
func checkDriver(cmd hostCmdFn, th hostThresholds) []Check {
	out, err := cmd("nvidia-smi", "--query-gpu=driver_version", "--format=csv,noheader")
	if err != nil {
		return []Check{{Name: "GPU 驱动", Passed: false,
			Detail: "nvidia-smi 不可用或无 GPU：" + err.Error(),
			Fix:    "确认 GPU 已安装且驱动已加载：lspci | grep -i nvidia；按《部署手册》安装驱动后重跑 ai-stack doctor"}}
	}
	ver := strings.TrimSpace(strings.Split(out, "\n")[0])
	major, ok := parseVersion(ver)
	if !ok {
		return []Check{{Name: "GPU 驱动", Passed: false, Detail: "驱动版本无法解析: " + ver,
			Fix: "重新安装 NVIDIA 驱动后重试"}}
	}
	if major < th.driverMajor() {
		return []Check{{Name: "GPU 驱动", Passed: false,
			Detail: fmt.Sprintf("驱动 %s 低于最低要求 %d.x", ver, th.driverMajor()),
			Fix:    fmt.Sprintf("升级 NVIDIA 驱动到 %d.x 及以上（院内离线驱动包见部署 U 盘），升级后执行 reboot", th.driverMajor())}}
	}
	return []Check{{Name: "GPU 驱动", Passed: true, Detail: fmt.Sprintf("驱动 %s（≥%d.x ✓）", ver, th.driverMajor())}}
}

// checkVram 显存检查。
func checkVram(cmd hostCmdFn, th hostThresholds) []Check {
	out, err := cmd("nvidia-smi", "--query-gpu=memory.total", "--format=csv,noheader,nounits")
	if err != nil {
		return []Check{{Name: "显存", Passed: false, Detail: "无法查询显存：" + err.Error(),
			Fix: "安装 NVIDIA 驱动后重试（nvidia-smi）"}}
	}
	mb, err := strconv.ParseInt(strings.TrimSpace(strings.Split(out, "\n")[0]), 10, 64)
	if err != nil {
		return []Check{{Name: "显存", Passed: false, Detail: "显存数值异常: " + out,
			Fix: "确认 GPU 型号与驱动匹配后重试"}}
	}
	if mb < th.vramMB() {
		return []Check{{Name: "显存", Passed: false,
			Detail: fmt.Sprintf("总显存 %d MB 低于最低要求 %d MB（模型加载需要）", mb, th.vramMB()),
			Fix:    "更换满足显存要求的 GPU，或在云端控制台调整模型规格"}}
	}
	return []Check{{Name: "显存", Passed: true, Detail: fmt.Sprintf("总显存 %d MB ✓", mb)}}
}

// checkDisk 数据盘余量检查。
func checkDisk(free hostFreeSpaceFn, th hostThresholds) []Check {
	dir := th.dataDir()
	avail, err := free(dir)
	if err != nil {
		return []Check{{Name: "磁盘余量", Passed: false,
			Detail: fmt.Sprintf("数据目录 %s 不存在或不可访问: %v", dir, err),
			Fix:    fmt.Sprintf("创建并挂载数据盘：mkdir -p %s && 按部署手册挂载", dir)}}
	}
	need := uint64(th.diskGB() * (1 << 30))
	if avail < need {
		return []Check{{Name: "磁盘余量", Passed: false,
			Detail: fmt.Sprintf("%s 仅剩 %.1f GB，低于所需 %.0f GB", dir, float64(avail)/(1<<30), th.diskGB()),
			Fix:    fmt.Sprintf("清理磁盘空间：du -h --max-depth=2 %s | sort -rh | head -20 定位大文件；或扩容数据盘", dir)}}
	}
	return []Check{{Name: "磁盘余量", Passed: true,
		Detail: fmt.Sprintf("%s 余量 %.0f GB ✓", dir, float64(avail)/(1<<30))}}
}

// checkNTP 时间同步检查。
func checkNTP(ctx context.Context, cmd hostCmdFn) []Check {
	out, err := cmd("timedatectl", "show", "-p", "NTPSynchronized", "--value")
	if err != nil {
		// 非 systemd 环境回退 ntpq
		out2, err2 := cmd("ntpq", "-p")
		if err2 != nil {
			return []Check{{Name: "时间同步", Passed: false,
				Detail: "无法确认时间同步状态：" + err.Error(),
				Fix:    "确认系统使用 systemd（timedatectl）或已安装 ntp（ntpq）；医院内网请指向院内 NTP 服务器"}}
		}
		if !strings.Contains(out2, "*") {
			return []Check{{Name: "时间同步", Passed: false, Detail: "NTP 尚未同步到任何时钟源",
				Fix: "配置院内 NTP：编辑 /etc/ntp.conf 加入 server <院内NTP地址>，然后 systemctl restart ntp"}}
		}
		return []Check{{Name: "时间同步", Passed: true, Detail: "NTP 已同步（ntpq）✓"}}
	}
	if strings.TrimSpace(out) != "yes" {
		return []Check{{Name: "时间同步", Passed: false, Detail: "系统时间未同步（签名/Token 校验会失败）",
			Fix: "timedatectl set-ntp true；医院内网请先指向院内 NTP 服务器（timedatectl set-ntp false 后编辑 /etc/systemd/timesyncd.conf）"}}
	}
	return []Check{{Name: "时间同步", Passed: true, Detail: "时间已同步 ✓"}}
}

// parseVersion 解析 "535.183.06"。
func parseVersion(v string) (major int, ok bool) {
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, false
	}
	major, err := strconv.Atoi(parts[0])
	return major, err == nil
}
