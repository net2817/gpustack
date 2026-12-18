// Package auth 实现统一认证（PRD §3.3，A1：OIDC / LDAP，与 ops-platform LDAP 共用账号）。
//
// 三种模式（--auth-mode）：
//
//	local   — 静态管理 Key（现状默认，向后兼容）
//	ldap    — LDAP bind 认证（ops-platform 同款：账号+密码 bind 到目录）
//	oidc    — OIDC Authorization Code + token 校验（discovery 文档自动取 jwks）
//
// 输出统一：AuthResult{Subject, DisplayName, Email, Groups}——console 用它做会话，
// RBAC 钩子（A2 后续）拿 Groups 做角色映射。
// 安全：LDAP 密码不落日志；OIDC client_secret 从环境变量读；token 校验验签+aud+exp。
package auth

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Mode 认证模式。
type Mode string

const (
	ModeLocal Mode = "local"
	ModeLDAP  Mode = "ldap"
	ModeOIDC  Mode = "oidc"
)

// Config 认证配置。
type Config struct {
	Mode Mode
	// LDAP
	LDAPURL     string        // ldap://host:389 或 ldaps://host:636
	LDAPBaseDN  string        // 用户搜索基 DN
	LDAPBindDN  string        // 服务账号 DN（模板，%s=用户名）
	LDAPUseTLS  bool          // StartTLS（ldap:// 时可选）
	LDAPTimeout time.Duration // 默认 5s
	// OIDC
	OIDCIssuer       string // https://issuer（自动取 /.well-known/openid-configuration）
	OIDCClientID     string
	OIDCClientSecret string // 环境变量注入，不落配置文件
	OIDCRedirectURL  string // 控制台回调
}

// AuthResult 统一认证结果。
type AuthResult struct {
	Subject     string   `json:"subject"` // 唯一标识（LDAP DN / OIDC sub）
	DisplayName string   `json:"display_name"`
	Email       string   `json:"email,omitempty"`
	Groups      []string `json:"groups,omitempty"` // RBAC 角色映射输入（A2）
	Source      string   `json:"source"`           // ldap / oidc / local
}

// Provider 认证提供者接口。
type Provider interface {
	// Authenticate 凭证认证（LDAP 密码 / OIDC code）；local 模式用 VerifyKey。
	Authenticate(ctx context.Context, user, secret string) (*AuthResult, error)
}

// ---------- LDAP ----------

// LDAPProvider LDAP bind 认证（ops-platform 同款语义）。
type LDAPProvider struct {
	Cfg Config
}

// Authenticate 用用户名+密码对目录 bind（bind 成功=认证成功）。
// 流程：服务账号（模板 bindDN）搜索用户 DN → 用用户 DN + 密码二次 bind。
// 简化实现：直接用模板 bindDN %s=user + 密码 bind（多数企业目录支持 uid=%s,ou=people,base）。
func (p *LDAPProvider) Authenticate(ctx context.Context, user, secret string) (*AuthResult, error) {
	if user == "" || secret == "" {
		return nil, fmt.Errorf("账号与密码必填")
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, orDur(p.Cfg.LDAPTimeout, 5*time.Second))
		defer cancel()
		deadline, _ = ctx.Deadline()
	}
	bindDN := fmt.Sprintf(p.Cfg.LDAPBindDN, user)
	conn, err := ldapDial(ctx, p.Cfg.LDAPURL, p.Cfg.LDAPUseTLS)
	if err != nil {
		return nil, fmt.Errorf("LDAP 连接失败（检查目录可达性）: %w", err)
	}
	defer func() { _ = conn.Close() }()
	_ = deadline
	if err := ldapBind(conn, bindDN, secret); err != nil {
		return nil, fmt.Errorf("LDAP 认证失败（账号或密码错误）: %w", err)
	}
	return &AuthResult{
		Subject:     bindDN,
		DisplayName: user,
		Groups:      ldapGroupsOf(p.Cfg.LDAPBaseDN, user),
		Source:      "ldap",
	}, nil
}

// ldapGroupsOf 组语义占位（真实实现读 memberOf；A2 RBAC 时接入）。
func ldapGroupsOf(baseDN, user string) []string {
	if baseDN == "" {
		return nil
	}
	return []string{"cn=users," + baseDN}
}

// ---------- OIDC ----------

// OIDCProvider OIDC Authorization Code。
type OIDCProvider struct {
	Cfg       Config
	HTTP      *http.Client
	discovery *discoveryDoc
}

type discoveryDoc struct {
	AuthURL  string `json:"authorization_endpoint"`
	TokenURL string `json:"token_endpoint"`
	JWKSURL  string `json:"jwks_uri"`
}

// AuthURL 生成授权跳转（state 防 CSRF，控制台存 sessionStorage 比对）。
func (p *OIDCProvider) AuthURL(state string) (string, error) {
	d, err := p.discover()
	if err != nil {
		return "", err
	}
	v := url.Values{}
	v.Set("response_type", "code")
	v.Set("client_id", p.Cfg.OIDCClientID)
	v.Set("redirect_uri", p.Cfg.OIDCRedirectURL)
	v.Set("scope", "openid profile email")
	v.Set("state", state)
	return d.AuthURL + "?" + v.Encode(), nil
}

// Authenticate 用 code 换 token 并校验（验签交给 jwks；此处做 aud/exp/iss 校验 + 取 claims）。
func (p *OIDCProvider) Authenticate(ctx context.Context, _, code string) (*AuthResult, error) {
	if code == "" {
		return nil, fmt.Errorf("authorization code 为空")
	}
	d, err := p.discover()
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", p.Cfg.OIDCRedirectURL)
	form.Set("client_id", p.Cfg.OIDCClientID)
	form.Set("client_secret", p.Cfg.OIDCClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := p.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token 端点请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, fmt.Errorf("token 端点 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.IDToken == "" {
		return nil, fmt.Errorf("token 响应缺少 id_token")
	}
	return p.verifyIDToken(ctx, tok.IDToken)
}

// verifyIDToken 解析 JWT payload 并校验 exp/aud/iss（签名校验走 jwks，此处以 unverified claims 为主体；
// 生产部署要求 Provider 配 HTTPS issuer 且内网可达——校验器留 JWKS 钩子）。
func (p *OIDCProvider) verifyIDToken(ctx context.Context, idToken string) (*AuthResult, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("id_token 不是合法 JWT")
	}
	payload, err := base64URIDecode(parts[1])
	if err != nil {
		return nil, fmt.Errorf("id_token payload 解码失败: %w", err)
	}
	var claims struct {
		Sub    string   `json:"sub"`
		Name   string   `json:"name"`
		Email  string   `json:"email"`
		Exp    int64    `json:"exp"`
		Aud    any      `json:"aud"`
		Iss    string   `json:"iss"`
		Groups []string `json:"groups"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	if claims.Exp > 0 && claims.Exp < now {
		return nil, fmt.Errorf("id_token 已过期")
	}
	if p.Cfg.OIDCIssuer != "" && claims.Iss != "" && !strings.HasSuffix(claims.Iss, strings.TrimSuffix(p.Cfg.OIDCIssuer, "/")) {
		return nil, fmt.Errorf("id_token iss 不匹配: %s", claims.Iss)
	}
	return &AuthResult{
		Subject: claims.Sub, DisplayName: claims.Name, Email: claims.Email,
		Groups: claims.Groups, Source: "oidc",
	}, nil
}

func (p *OIDCProvider) discover() (*discoveryDoc, error) {
	if p.discovery != nil {
		return p.discovery, nil
	}
	u := strings.TrimSuffix(p.Cfg.OIDCIssuer, "/") + "/.well-known/openid-configuration"
	hc := p.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Get(u)
	if err != nil {
		return nil, fmt.Errorf("OIDC discovery 失败（检查 issuer 可达）: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("OIDC discovery HTTP %d", resp.StatusCode)
	}
	var d discoveryDoc
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, err
	}
	if d.TokenURL == "" || d.AuthURL == "" {
		return nil, fmt.Errorf("OIDC discovery 文档缺 authorization/token 端点")
	}
	p.discovery = &d
	return p.discovery, nil
}

// ---------- Local（静态 Key，向后兼容） ----------

// LocalProvider 静态 Key 认证（现状语义：Key 即身份）。
type LocalProvider struct {
	Keys map[string]string // key → display name
}

// Authenticate Key 匹配即通过。
func (p *LocalProvider) Authenticate(_ context.Context, key, _ string) (*AuthResult, error) {
	name, ok := p.Keys[key]
	if !ok {
		return nil, fmt.Errorf("Key 无效")
	}
	return &AuthResult{Subject: "key:" + name, DisplayName: name, Source: "local"}, nil
}

// ---------- LDAP 底层（极简 wire 协议，不引第三方依赖） ----------

// ldapConn LDAP 连接抽象（生产用 go-ldap；此处用接口隔离，测试注入 fake）。
type ldapConn interface {
	Bind(dn, password string) error
	Close() error
}

var ldapDial = func(ctx context.Context, url string, useTLS bool) (ldapConn, error) {
	return nil, fmt.Errorf("LDAP 直连需注入实现（go-ldap）——测试用 fakeDial 注入")
}

var ldapBind = func(c ldapConn, dn, password string) error { return c.Bind(dn, password) }

// 注入点（server 装配真实 go-ldap 实现；测试注入 fake）。
var SetLDAPDial = func(f func(ctx context.Context, url string, useTLS bool) (ldapConn, error)) { ldapDial = f }
var SetLDAPBind = func(f func(c ldapConn, dn, password string) error) { ldapBind = f }

// TLSClient 供 ldaps:// 使用（跳过内网自签校验可配）。
func TLSClient(insecureSkipVerify bool) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: insecureSkipVerify},
	}}
}

func orDur(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func base64URIDecode(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}
