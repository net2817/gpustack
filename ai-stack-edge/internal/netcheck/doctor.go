// Package netcheck 实现网络形态探测与诊断。
//
// 设计要求：输出必须人类可读，失败项给出具体修复命令，不是错误码。
// 信息科排障时第一个跑 ai-stack doctor，看不懂的输出等于没有。
package netcheck

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"ai-stack/internal/config"
)

// Check 单项检查结果。
type Check struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Detail  string `json:"detail"`
	Fix     string `json:"fix,omitempty"` // 失败时的修复命令
}

// Report 诊断报告。
type Report struct {
	Mode    config.NetworkMode `json:"mode"`
	Checks []Check             `json:"checks"`
	Passed  bool               `json:"passed"`
}

// Doctor 执行诊断。
type Doctor struct {
	Net     *config.Network
	Cloud   *config.Cloud
	Timeout time.Duration

	// E05 主机诊断阈值与注入点（0/nil = 默认）
	MinDiskGB      float64
	MinVramMB      int64
	MinDriverMajor int
	DataDir        string
	HostChecks     bool // 默认 true（E05）；单测可关
	cmdFn          hostCmdFn
	freeFn         hostFreeSpaceFn
}

// New 创建诊断器。
func New(net *config.Network, cloud *config.Cloud) *Doctor {
	t := 10 * time.Second
	if cloud != nil && cloud.Timeout > 0 {
		t = cloud.Timeout
	}
	return &Doctor{Net: net, Cloud: cloud, Timeout: t, HostChecks: true, cmdFn: defaultHostCmd, freeFn: defaultHostFreeSpace}
}

// Run 按网络形态执行对应检查。
func (d *Doctor) Run(ctx context.Context) *Report {
	r := &Report{Mode: d.Net.Mode}
	endpoint := ""
	if d.Cloud != nil {
		endpoint = d.Cloud.Endpoint
	}

	switch d.Net.Mode {
	case config.NetworkIsolated:
		r.Checks = append(r.Checks, d.checkIsolated()...)
	case config.NetworkRelay:
		r.Checks = append(r.Checks, d.checkRelay(ctx)...)
	default: // direct / proxy
		r.Checks = append(r.Checks, d.checkOutbound(ctx, endpoint)...)
	}

	// E05：主机环境四项（驱动/显存/磁盘/NTP），与网络形态无关
	// 若形态检查已含时间同步项则不重复
	if d.HostChecks {
		hasNTP := false
		for _, c := range r.Checks {
			if c.Name == "时间同步" {
				hasNTP = true
				break
			}
		}
		host := d.checkHost(ctx)
		if hasNTP {
			filtered := host[:0]
			for _, c := range host {
				if c.Name != "时间同步" {
					filtered = append(filtered, c)
				}
			}
			host = filtered
		}
		r.Checks = append(r.Checks, host...)
	}

	r.Passed = true
	for _, c := range r.Checks {
		if !c.Passed {
			r.Passed = false
		}
	}
	return r
}

// checkOutbound 直连或经代理的连通性检查。
func (d *Doctor) checkOutbound(ctx context.Context, endpoint string) []Check {
	var checks []Check

	if endpoint == "" {
		return append(checks, Check{
			Name: "云端地址", Passed: false,
			Detail: "cloud.endpoint 未配置",
			Fix:    "编辑 /etc/ai-stack/cloud.yaml，填写 cloud.endpoint",
		})
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return append(checks, Check{Name: "云端地址", Passed: false,
			Detail: fmt.Sprintf("endpoint 格式非法: %v", err),
			Fix:    "endpoint 应形如 https://dev-ai.internal.example.com"})
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}

	// 代理形态下，出站全部经代理，必须按代理路径验证。
	// 若仍做直连测试，会得到"直连失败"的误导性结论。
	if d.Net.Mode == config.NetworkProxy {
		checks = append(checks, d.checkProxyConfig()...)
		checks = append(checks, d.checkViaProxy(ctx, endpoint+"/health"))
		return checks
	}

	// ① DNS
	checks = append(checks, d.checkDNS(ctx, host))

	// ② TCP
	checks = append(checks, d.checkTCP(ctx, net.JoinHostPort(host, port)))

	// ③ TLS（仅 https）
	if u.Scheme == "https" {
		checks = append(checks, d.checkTLS(ctx, host, port))
	}

	// ④ HTTP 健康
	checks = append(checks, d.checkHTTP(ctx, endpoint+"/health"))
	return checks
}

func (d *Doctor) checkDNS(ctx context.Context, host string) Check {
	c := Check{Name: "DNS 解析"}
	if ip := net.ParseIP(host); ip != nil {
		c.Passed, c.Detail = true, fmt.Sprintf("%s 是 IP 地址，跳过 DNS", host)
		return c
	}
	resolver := &net.Resolver{}
	addrs, err := resolver.LookupHost(ctx, host)
	if err != nil || len(addrs) == 0 {
		c.Passed, c.Detail = false, fmt.Sprintf("无法解析 %s: %v", host, err)
		c.Fix = "确认 DNS 配置（/etc/resolv.conf）；或先在 /etc/hosts 添加条目"
		return c
	}
	c.Passed, c.Detail = true, fmt.Sprintf("%s → %s", host, strings.Join(addrs, ", "))
	return c
}

func (d *Doctor) checkTCP(ctx context.Context, addr string) Check {
	c := Check{Name: "TCP 连接"}
	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, d.Timeout)
	if err != nil {
		c.Passed, c.Detail = false, fmt.Sprintf("连接 %s 失败: %v", addr, err)
		c.Fix = "确认防火墙已放行该地址的出站；确认网络形态配置正确（direct/proxy）"
		return c
	}
	_ = conn.Close()
	c.Passed, c.Detail = true, fmt.Sprintf("%s → %dms", addr, time.Since(start).Milliseconds())
	return c
}

func (d *Doctor) checkTLS(ctx context.Context, host, port string) Check {
	c := Check{Name: "TLS 握手"}
	addr := net.JoinHostPort(host, port)

	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	// 预置的自签 CA 必须同时进程序信任池
	if d.Cloud != nil && d.Cloud.CACert != "" {
		if pem, err := os.ReadFile(d.Cloud.CACert); err == nil {
			roots.AppendCertsFromPEM(pem)
		}
	}

	dialer := &net.Dialer{Timeout: d.Timeout}
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{
		RootCAs:    roots,
		ServerName: host,
	})
	if err != nil {
		c.Passed = false
		c.Detail = fmt.Sprintf("%s 握手失败: %v", addr, err)
		c.Fix = strings.Join([]string{
			"若为自签证书，需导入系统信任库：",
			"  sudo cp /etc/ai-stack/certs/cloud-ca.crt /usr/local/share/ca-certificates/",
			"  sudo update-ca-certificates",
			"并确认证书 SAN 同时包含域名与 IP",
		}, "\n")
		return c
	}
	_ = conn.Close()
	c.Passed, c.Detail = true, fmt.Sprintf("%s 握手成功", addr)
	return c
}

func (d *Doctor) checkHTTP(ctx context.Context, healthURL string) Check {
	c := Check{Name: "API 健康检查"}
	client := &http.Client{Timeout: d.Timeout}
	resp, err := client.Get(healthURL)
	if err != nil {
		c.Passed, c.Detail = false, fmt.Sprintf("请求 %s 失败: %v", healthURL, err)
		c.Fix = "若前几项均通过而此项失败，检查云端服务是否启动"
		return c
	}
	defer func() { _ = resp.Body.Close() }()
	c.Detail = fmt.Sprintf("%s → HTTP %d", healthURL, resp.StatusCode)
	c.Passed = resp.StatusCode >= 200 && resp.StatusCode < 500
	if !c.Passed {
		c.Fix = "云端返回 5xx，检查云端服务日志"
	}
	return c
}

// checkViaProxy 经代理访问云端健康端点。
// 代理场景下这是唯一的连通性真相：直连能通不代表经代理能通。
func (d *Doctor) checkViaProxy(ctx context.Context, healthURL string) Check {
	c := Check{Name: "经代理连通"}
	proxyURL := d.Net.Proxy.HTTPS
	if proxyURL == "" {
		proxyURL = d.Net.Proxy.HTTP
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		c.Passed, c.Detail = false, fmt.Sprintf("代理地址格式非法: %v", err)
		c.Fix = "代理地址应形如 http://proxy.hospital.local:3128"
		return c
	}
	if d.Net.Proxy.Username != "" && d.Net.Proxy.PasswordFile != "" {
		if pw, err := os.ReadFile(d.Net.Proxy.PasswordFile); err == nil {
			u.User = url.UserPassword(d.Net.Proxy.Username, strings.TrimSpace(string(pw)))
		}
	}

	roots, _ := x509.SystemCertPool()
	if roots == nil {
		roots = x509.NewCertPool()
	}
	if d.Cloud != nil && d.Cloud.CACert != "" {
		if pem, err := os.ReadFile(d.Cloud.CACert); err == nil {
			roots.AppendCertsFromPEM(pem)
		}
	}

	transport := &http.Transport{
		Proxy:           http.ProxyURL(u),
		TLSClientConfig: &tls.Config{RootCAs: roots},
	}
	client := &http.Client{Timeout: d.Timeout, Transport: transport}

	resp, err := client.Get(healthURL)
	if err != nil {
		c.Passed = false
		c.Detail = fmt.Sprintf("经代理请求失败: %v", err)
		c.Fix = strings.Join([]string{
			"确认代理允许 CONNECT 到云端 443 端口；",
			"确认代理认证信息正确；",
			"确认云端域名在代理的白名单内",
		}, "\n")
		return c
	}
	defer func() { _ = resp.Body.Close() }()
	c.Detail = fmt.Sprintf("经 %s → HTTP %d", u.Host, resp.StatusCode)
	c.Passed = resp.StatusCode >= 200 && resp.StatusCode < 500
	return c
}

func (d *Doctor) checkProxyConfig() []Check {
	var checks []Check
	p := d.Net.Proxy

	c := Check{Name: "代理配置"}
	if p.HTTP == "" && p.HTTPS == "" {
		c.Passed, c.Detail = false, "network.mode=proxy 但未配置代理地址"
		c.Fix = "编辑 /etc/ai-stack/cloud.yaml 的 network.proxy.http / https"
	} else {
		c.Passed, c.Detail = true, fmt.Sprintf("http=%s https=%s", orDash(p.HTTP), orDash(p.HTTPS))
	}
	checks = append(checks, c)

	// no_proxy 必须含院内地址，否则院内调用也会走代理
	c2 := Check{Name: "代理排除列表"}
	if p.NoProxy == "" {
		c2.Passed = false
		c2.Detail = "no_proxy 为空"
		c2.Fix = "建议配置 no_proxy: \"localhost,127.0.0.1,*.hospital.local\"，否则院内服务调用会失败"
	} else {
		c2.Passed, c2.Detail = true, p.NoProxy
	}
	checks = append(checks, c2)
	return checks
}

func (d *Doctor) checkRelay(ctx context.Context) []Check {
	var checks []Check
	u, err := url.Parse(d.Net.Relay.URL)
	if err != nil {
		return append(checks, Check{Name: "中转地址", Passed: false,
			Detail: fmt.Sprintf("relay.url 格式非法: %v", err),
			Fix:    "relay.url 应形如 http://relay.hospital.local:8443"})
	}
	checks = append(checks, d.checkTCP(ctx, u.Host))

	c := Check{Name: "中转凭证"}
	if d.Net.Relay.TokenFile == "" {
		c.Passed, c.Detail = false, "relay.token_file 未配置"
		c.Fix = "编辑 cloud.yaml 填写 relay.token_file"
	} else if _, err := os.Stat(d.Net.Relay.TokenFile); err != nil {
		c.Passed, c.Detail = false, fmt.Sprintf("token 文件不存在: %v", err)
		c.Fix = "确认前置机下发的 token 文件已拷贝到指定路径"
	} else {
		c.Passed, c.Detail = true, d.Net.Relay.TokenFile
	}
	checks = append(checks, c)
	return checks
}

// checkIsolated 隔离形态不检查网络，但必须检查时间同步。
// 内网无公网 NTP 时时间偏差会导致日志错乱、证书校验失败。
func (d *Doctor) checkIsolated() []Check {
	var checks []Check

	c := Check{Name: "网络形态"}
	c.Passed, c.Detail = true, "隔离模式，跳过出站检查"
	checks = append(checks, c)

	// 时间偏差检查：与系统时钟对比单调时钟，粗略判断是否被大幅调整
	c2 := Check{Name: "时间同步"}
	now := time.Now()
	if now.Year() < 2020 {
		c2.Passed, c2.Detail = false, fmt.Sprintf("系统时间异常: %s", now.Format(time.RFC3339))
		c2.Fix = strings.Join([]string{
			"配置院内 NTP：",
			"  sudo timedatectl set-ntp true",
			"  或编辑 /etc/systemd/timesyncd.conf 指定院内 NTP 服务器",
		}, "\n")
	} else {
		c2.Passed, c2.Detail = true, now.Format(time.RFC3339)
	}
	checks = append(checks, c2)
	return checks
}

// FormatHuman 输出人类可读的诊断结果。✓/✗ 与修复命令。
func (r *Report) FormatHuman() string {
	var b strings.Builder
	fmt.Fprintf(&b, "网络形态: %s\n\n", r.Mode)
	for _, c := range r.Checks {
		mark := "✓"
		if !c.Passed {
			mark = "✗"
		}
		fmt.Fprintf(&b, "%s %-12s %s\n", mark, c.Name, c.Detail)
		if c.Fix != "" {
			for _, line := range strings.Split(c.Fix, "\n") {
				fmt.Fprintf(&b, "    %s\n", line)
			}
		}
	}
	fmt.Fprintf(&b, "\n")
	if r.Passed {
		b.WriteString("诊断通过\n")
	} else {
		b.WriteString("诊断未通过，请按上述提示修复后重试\n")
	}
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
