// Package notify 实现告警通知外推（PRD v2.0 D3）：告警触发后推送到 webhook/IM。
//
// 通道：
//   - generic webhook（POST JSON，含告警全字段）
//   - 企业微信机器人（key → https://qyapi.weixin.qq.com/cgi-bin/webhook/send）
//   - 钉钉机器人（access_token + 可选 secret 签名）
//   - 飞书机器人（webhook URL）
//
// 语义（state-coverage 恢复联动）： firing → notify(resolved=false)；恢复 → notify(resolved=true)。
// 重试：3 次指数退避（1s/2s/4s）；失败不阻塞告警主流程（通知失败落日志）。
// 配置：JSON 注入（--notify-config 或 NotifyConfig.Load），通道可多路并发。
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Alert 通知载荷（与 monitor.Alert 字段对齐，解耦避免循环依赖）。
type Alert struct {
	TS        string  `json:"ts"`
	Rule      string  `json:"rule"`
	Series    string  `json:"series"`
	Value     float64 `json:"value"`
	Threshold float64 `json:"threshold"`
	Severity  string  `json:"severity"`
	Message   string  `json:"message"`
	Resolved  bool    `json:"resolved"`
}

// ChannelConfig 单通道配置。
type ChannelConfig struct {
	Type     string `json:"type"`             // webhook / wecom / dingtalk / feishu
	URL      string `json:"url"`              // webhook 完整地址 / 机器人 webhook
	Secret   string `json:"secret,omitempty"` // 钉钉签名密钥
	TimeoutS int    `json:"timeout_s,omitempty"`
}

// Config 通知配置。
type Config struct {
	Channels []ChannelConfig `json:"channels"`
}

// Load 从 JSON 字节加载（server --notify-config）。
func Load(raw []byte) (*Config, error) {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if len(c.Channels) == 0 {
		return nil, fmt.Errorf("notify 配置至少一个通道")
	}
	for i, ch := range c.Channels {
		if ch.URL == "" {
			return nil, fmt.Errorf("channels[%d].url 必填", i)
		}
	}
	return &c, nil
}

// Notifier 多路通知器（并发推送，等待全部完成或超时）。
type Notifier struct {
	cfg  Config
	hc   *http.Client
	mu   sync.Mutex
	last map[string]time.Time // 规则 → 上次通知时间（同规则 60s 去重）
}

// New 创建。
func New(cfg Config) *Notifier {
	return &Notifier{cfg: cfg, hc: &http.Client{Timeout: 10 * time.Second}, last: map[string]time.Time{}}
}

// Notify 推送一条告警（firing/resolved 都推）。全部通道并发；返回错误聚合（不影响主流程调用方）。
func (n *Notifier) Notify(ctx context.Context, a Alert) error {
	n.mu.Lock()
	if t, ok := n.last[a.Rule]; ok && time.Since(t) < 60*time.Second && !a.Resolved {
		n.mu.Unlock()
		return nil // 同规则 60s 去重（恢复通知不去重）
	}
	n.last[a.Rule] = time.Now()
	n.mu.Unlock()

	var wg sync.WaitGroup
	errCh := make(chan error, len(n.cfg.Channels))
	for _, ch := range n.cfg.Channels {
		wg.Add(1)
		go func(ch ChannelConfig) {
			defer wg.Done()
			if err := n.sendWithRetry(ctx, ch, a); err != nil {
				errCh <- fmt.Errorf("%s: %w", ch.Type, err)
			}
		}(ch)
	}
	wg.Wait()
	close(errCh)
	var errs []string
	for e := range errCh {
		errs = append(errs, e.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("通知失败（%d/%d 通道）: %s", len(errs), len(n.cfg.Channels), strings.Join(errs, "; "))
	}
	return nil
}

// sendWithRetry 指数退避重试（1s/2s/4s）。
func (n *Notifier) sendWithRetry(ctx context.Context, ch ChannelConfig, a Alert) error {
	backoff := time.Second
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(backoff)
			backoff *= 2
		}
		lastErr = n.sendOnce(ctx, ch, a)
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

func (n *Notifier) sendOnce(ctx context.Context, ch ChannelConfig, a Alert) error {
	timeout := time.Duration(ch.TimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	hc := &http.Client{Timeout: timeout}
	switch ch.Type {
	case "webhook":
		body, _ := json.Marshal(map[string]any{"alert": a, "source": "pime"})
		resp, err := hc.Post(ch.URL, "application/json", bytes.NewReader(body))
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil
	case "wecom":
		return n.postIM(ctx, hc, ch.URL, map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"content": imText(a)},
		})
	case "dingtalk":
		u := ch.URL
		if ch.Secret != "" {
			ts := fmt.Sprint(time.Now().UnixMilli())
			sign := dingSign(ts, ch.Secret)
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			u = fmt.Sprintf("%s%s&timestamp=%s&sign=%s", u, sep, ts, url.QueryEscape(sign))
		}
		return n.postIM(ctx, hc, u, map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"title": "PIME 告警", "text": imText(a)},
		})
	case "feishu":
		return n.postIM(ctx, hc, ch.URL, map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": imText(a)},
		})
	default:
		return fmt.Errorf("未知通道类型 %q（webhook/wecom/dingtalk/feishu）", ch.Type)
	}
}

func (n *Notifier) postIM(ctx context.Context, hc *http.Client, u string, payload map[string]any) error {
	body, _ := json.Marshal(payload)
	resp, err := hc.Post(u, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		b, _ := ioReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(b), 120))
	}
	return nil
}

func imText(a Alert) string {
	status := "🔴 触发"
	if a.Resolved {
		status = "🟢 已恢复"
	}
	return fmt.Sprintf("**PIME 告警 %s**\n规则: %s\n指标: %s\n当前值: %.2f（阈值 %.2f）\n级别: %s\n时间: %s",
		status, a.Rule, a.Series, a.Value, a.Threshold, a.Severity, a.TS)
}

func dingSign(ts, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\n" + secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ioReadAll 兼容helper。
func ioReadAll(r interface{ Read([]byte) (int, error) }) ([]byte, error) {
	buf := make([]byte, 0, 512)
	tmp := make([]byte, 256)
	for {
		n, err := r.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf, err
		}
	}
}
