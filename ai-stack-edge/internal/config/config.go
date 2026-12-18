// Package config 定义院端运行时的全部配置结构。
//
// 设计原则（见《院端运行时-五项确认的落地设计》附录）：
// 六个配置文件职责单一、互不重叠，信息科排障时能快速定位是哪一类问题。
package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// NetworkMode 网络形态。决定"能不能联"，与业务模式（要不要用在线能力）正交。
type NetworkMode string

const (
	NetworkDirect   NetworkMode = "direct"   // 形态 A：可直连云端
	NetworkProxy    NetworkMode = "proxy"    // 形态 B：经医院代理出站
	NetworkRelay    NetworkMode = "relay"    // 形态 C：经院内前置机中转
	NetworkIsolated NetworkMode = "isolated" // 形态 D：完全隔离
)

// BusinessMode 业务模式。决定"用不用在线能力"。
type BusinessMode string

const (
	ModeOnline  BusinessMode = "online"
	ModeOffline BusinessMode = "offline"
)

// Cloud 云端地址与证书。全文件唯一来源，代码中禁止硬编码域名。
type Cloud struct {
	Endpoint string      `yaml:"endpoint"`
	CACert   string      `yaml:"ca_cert_path"`
	Proxy    ProxyConfig `yaml:"proxy"`
	Relay    RelayConfig `yaml:"relay"`
	Timeout  time.Duration `yaml:"timeout"`
}

// ProxyConfig 形态 B 的代理设置。
type ProxyConfig struct {
	Enabled      bool   `yaml:"enabled"`
	HTTP         string `yaml:"http"`
	HTTPS        string `yaml:"https"`
	NoProxy      string `yaml:"no_proxy"`
	Username     string `yaml:"username"`
	PasswordFile string `yaml:"password_file"`
}

// RelayConfig 形态 C 的中转设置。
type RelayConfig struct {
	Enabled   bool   `yaml:"enabled"`
	URL       string `yaml:"url"`
	TokenFile string `yaml:"token_file"`
}

// Network 网络形态总配置。
type Network struct {
	Mode  NetworkMode `yaml:"mode"`
	Proxy ProxyConfig `yaml:"proxy"`
	Relay RelayConfig `yaml:"relay"`
}

// Mode 业务模式配置。
type Mode struct {
	Mode    BusinessMode   `yaml:"mode"`
	Online  *OnlineConfig  `yaml:"online,omitempty"`
	Offline *OfflineConfig `yaml:"offline,omitempty"`
}

// OnlineConfig 在线模式的业务参数。
type OnlineConfig struct {
	HeartbeatIntervalS int         `yaml:"heartbeat_interval_s"`
	ModelSource        ModelSource `yaml:"model_source"`
	Telemetry          Telemetry   `yaml:"telemetry"`
}

// OfflineConfig 离线模式的业务参数。
type OfflineConfig struct {
	ModelSource        ModelSource `yaml:"model_source"`
	Telemetry          Telemetry   `yaml:"telemetry"`
	LocalRetentionDays int         `yaml:"local_retention_days"`
}

// ModelSource 模型来源。
type ModelSource struct {
	Type      string `yaml:"type"` // cloud | registry | bundle | local_path
	Registry  string `yaml:"registry"`
	BundleDir string `yaml:"bundle_dir"`
}

// Telemetry 用量上报。字段白名单是硬要求：不在白名单的一律不上报。
type Telemetry struct {
	Enabled         bool     `yaml:"enabled"`
	ReportIntervalS int      `yaml:"report_interval_s"`
	IncludeFields   []string `yaml:"include_fields"`
	ExcludeFields   []string `yaml:"exclude_fields"`
}

// Identity 租户标识。由云端签发，院端不可自行生成。
type Identity struct {
	TenantID          string `yaml:"id"`
	Name              string `yaml:"name"`
	RegistrationToken string `yaml:"registration_token"`
	CredentialPath    string `yaml:"credential_path"`
}

// GPUProfile 单一卡型的能力描述与默认参数。
type GPUProfile struct {
	Match    ProfileMatch `yaml:"match"`
	VramGB   int          `yaml:"vram_gb"`
	Compute  string       `yaml:"compute"`
	Features Features     `yaml:"features"`
	Engine   EnginePref   `yaml:"engine"`
	Defaults EngineParams `yaml:"defaults"`
	Role     string       `yaml:"role"` // cloud | edge
	Verified bool         `yaml:"verified"`
	Notes    string       `yaml:"notes"`
}

// ProfileMatch 卡型匹配规则。
type ProfileMatch struct {
	Vendor     string `yaml:"vendor"`
	ModelRegex string `yaml:"model_regex"`
}

// Features 硬件特性。
type Features struct {
	FP8    bool `yaml:"fp8"`
	MIG    bool `yaml:"mig"`
	NVLink bool `yaml:"nvlink"`
}

// EnginePref 引擎偏好。
type EnginePref struct {
	Preferred string `yaml:"preferred"`
	Fallback  string `yaml:"fallback"`
}

// EngineParams 引擎启动参数默认值。
type EngineParams struct {
	Quantization         string  `yaml:"quantization"`
	GPUMemoryUtilization float64 `yaml:"gpu_memory_utilization"`
	MaxModelLen          int     `yaml:"max_model_len"`
	MaxModelSizeB        float64 `yaml:"max_model_size_b"`
}

// Profiles 卡型能力表。
type Profiles struct {
	Profiles []GPUProfile `yaml:"profiles"`
}

// LoadCloud 读取 cloud.yaml。
func LoadCloud(path string) (*Cloud, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	// cloud 段嵌套在顶层 "cloud:" 键下
	var raw struct {
		Cloud Cloud `yaml:"cloud"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}
	c := raw.Cloud
	if c.Endpoint == "" {
		return nil, fmt.Errorf("%s 缺少 cloud.endpoint", path)
	}
	if c.Timeout == 0 {
		c.Timeout = 30 * time.Second
	}
	return &c, nil
}

// LoadNetwork 读取 cloud.yaml 的 network 段。
func LoadNetwork(path string) (*Network, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var raw struct {
		Network Network `yaml:"network"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}
	n := raw.Network
	if n.Mode == "" {
		n.Mode = NetworkDirect
	}
	if err := n.Validate(); err != nil {
		return nil, err
	}
	return &n, nil
}

// Validate 校验网络形态配置的完整性。
func (n *Network) Validate() error {
	switch n.Mode {
	case NetworkProxy:
		if n.Proxy.HTTP == "" && n.Proxy.HTTPS == "" {
			return fmt.Errorf("network.mode=proxy 但未配置 proxy.http / proxy.https")
		}
	case NetworkRelay:
		if n.Relay.URL == "" {
			return fmt.Errorf("network.mode=relay 但未配置 relay.url")
		}
	case NetworkDirect, NetworkIsolated:
	default:
		return fmt.Errorf("network.mode 非法: %q（可选 direct/proxy/relay/isolated）", n.Mode)
	}
	return nil
}

// LoadMode 读取 mode.yaml。
func LoadMode(path string) (*Mode, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var m Mode
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}
	if m.Mode == "" {
		m.Mode = ModeOffline
	}
	if m.Mode == ModeOnline && m.Online == nil {
		m.Online = &OnlineConfig{HeartbeatIntervalS: 30}
	}
	if m.Mode == ModeOffline && m.Offline == nil {
		m.Offline = &OfflineConfig{LocalRetentionDays: 90}
	}
	return &m, nil
}

// LoadIdentity 读取 identity.yaml。
func LoadIdentity(path string) (*Identity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var id Identity
	if err := yaml.Unmarshal(data, &id); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}
	if id.TenantID == "" {
		return nil, fmt.Errorf("%s 缺少 tenant.id（须由云端签发，不可自行生成）", path)
	}
	return &id, nil
}

// LoadProfiles 读取 gpu_profiles.yaml。文件缺失时用内置表兜底，不阻断启动。
func LoadProfiles(path string) (*Profiles, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return builtinProfiles(), nil
	}
	var p Profiles
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}
	return &p, nil
}

// builtinProfiles 内置卡型表。
func builtinProfiles() *Profiles {
	return &Profiles{Profiles: []GPUProfile{
		{
			Match:    ProfileMatch{Vendor: "nvidia", ModelRegex: "H100"},
			VramGB:   80,
			Features: Features{FP8: true, MIG: true},
			Engine:   EnginePref{Preferred: "vllm"},
			Defaults: EngineParams{Quantization: "fp8", GPUMemoryUtilization: 0.92, MaxModelLen: 131072, MaxModelSizeB: 141},
			Role:     "cloud", Verified: true,
		},
		{
			Match:    ProfileMatch{Vendor: "nvidia", ModelRegex: "L4"},
			VramGB:   24,
			Features: Features{FP8: true},
			Engine:   EnginePref{Preferred: "vllm", Fallback: "sglang"},
			Defaults: EngineParams{Quantization: "fp8", GPUMemoryUtilization: 0.90, MaxModelLen: 32768, MaxModelSizeB: 14},
			Role:     "edge", Verified: false,
		},
	}}
}
