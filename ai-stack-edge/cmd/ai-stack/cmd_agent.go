package main

// cmd_agent 实现 `ai-stack agent`：节点代理（PRD F-C01）。
//
// 每 15s 采集本机 GPU 状态（nvidia-smi）并上报云端 /agent/heartbeat。
// 云端状态刷新延迟 <30s（PRD 验收）；上报失败静默重试（不中断本机服务）。
import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func cmdAgent(args []string) error {
	var endpointStr, nodeID, mode, caCertPath, relayToken string
	var intervalS int
	intervalS = 15
	nodeID, _ = os.Hostname()
	mode = "baremetal"
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--endpoint" && i+1 < len(args):
			i++
			endpointStr = args[i]
		case strings.HasPrefix(args[i], "--endpoint="):
			endpointStr = strings.TrimPrefix(args[i], "--endpoint=")
		case args[i] == "--node-id" && i+1 < len(args):
			i++
			nodeID = args[i]
		case strings.HasPrefix(args[i], "--node-id="):
			nodeID = strings.TrimPrefix(args[i], "--node-id=")
		case args[i] == "--interval" && i+1 < len(args):
			i++
			fmt.Sscanf(args[i], "%d", &intervalS)
		case strings.HasPrefix(args[i], "--interval="):
			fmt.Sscanf(strings.TrimPrefix(args[i], "--interval="), "%d", &intervalS)
		case args[i] == "--mode" && i+1 < len(args):
			i++
			mode = args[i]
		case strings.HasPrefix(args[i], "--mode="):
			mode = strings.TrimPrefix(args[i], "--mode=")
		case args[i] == "--ca-cert" && i+1 < len(args):
			i++
			caCertPath = args[i]
		case strings.HasPrefix(args[i], "--ca-cert="):
			caCertPath = strings.TrimPrefix(args[i], "--ca-cert=")
		case args[i] == "--relay-token" && i+1 < len(args):
			i++
			relayToken = args[i]
		case strings.HasPrefix(args[i], "--relay-token="):
			relayToken = strings.TrimPrefix(args[i], "--relay-token=")
		default:
			return fmt.Errorf("未知参数: %s", args[i])
		}
	}
	if endpointStr == "" {
		return fmt.Errorf("--endpoint 必填（云端控制面地址，如 http://172.25.1.212:8090）")
	}
	hn, _ := os.Hostname()
	url := strings.TrimRight(endpointStr, "/") + "/agent/heartbeat"
	fmt.Printf("节点代理启动: %s → %s（每 %ds 上报，Ctrl+C 退出）\n", nodeID, url, intervalS)

	client := &http.Client{Timeout: 10 * time.Second}
	if caCertPath != "" {
		pem, err := os.ReadFile(caCertPath)
		if err != nil {
			return fmt.Errorf("读取 CA 证书 %s: %w", caCertPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("CA 证书解析失败: %s", caCertPath)
		}
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}
		fmt.Printf("已加载自签 CA: %s\n", caCertPath)
	}
	// 本机可达地址（出站 IP）：Deployment 端点/探活用（主机名在多网卡节点上不可靠）
	addr := localAddress(endpointStr)
	for {
		gpus := queryGPUs()
		payload, _ := json.Marshal(map[string]any{
			"id": nodeID, "hostname": hn, "address": addr, "mode": mode,
			"gpus": gpus, "agent_version": version,
		})
		resp, err := func() (*http.Response, error) {
		req, err := http.NewRequest("POST", url, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		// B4 形态 C：endpoint 指向院内前置机时带 relay token（前置机校验后转发云端）
		if relayToken != "" {
			req.Header.Set("X-Relay-Token", relayToken)
		}
		return client.Do(req)
	}()
		if err != nil {
			fmt.Printf("%s 上报失败（下轮重试）: %v\n", time.Now().Format("15:04:05"), err)
		} else {
			_ = resp.Body.Close()
			fmt.Printf("%s 上报成功: %d 卡\n", time.Now().Format("15:04:05"), len(gpus))
		}
		time.Sleep(time.Duration(intervalS) * time.Second)
	}
}

// localAddress 本机出站 IP（UDP dial 目标地址，不发包；失败返回空串）。
func localAddress(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return ""
	}
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "https" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	c, err := net.DialTimeout("udp", host, 2*time.Second)
	if err != nil {
		return ""
	}
	defer func() { _ = c.Close() }()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

// queryGPUs 采集本机 GPU（nvidia-smi；失败返回空表=无卡节点也上报心跳）。
func queryGPUs() []map[string]any {
	out, err := exec.Command("nvidia-smi",
		"--query-gpu=index,name,memory.used,memory.total,driver_version,temperature.gpu,power.draw,utilization.gpu",
		"--format=csv,noheader,nounits").Output()
	if err != nil {
		return []map[string]any{}
	}
	var gpus []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ", ")
		if len(f) != 8 {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimSpace(f[0]))
		used, _ := strconv.ParseInt(strings.TrimSpace(f[2]), 10, 64)
		total, _ := strconv.ParseInt(strings.TrimSpace(f[3]), 10, 64)
		temp, _ := strconv.Atoi(strings.TrimSpace(f[5]))
		power, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(f[6]), ".00"))
		util, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(f[7]), " %"))
		gpus = append(gpus, map[string]any{
			"index": idx, "model": strings.TrimSpace(f[1]),
			"used_mb": used, "vram_mb": total,
			"driver": strings.TrimSpace(f[4]),
			"temp_c": temp, "power_w": power, "util_pct": util,
		})
	}
	if gpus == nil {
		gpus = []map[string]any{}
	}
	return gpus
}
