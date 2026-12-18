package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---------- LDAP（fake 注入） ----------

type fakeConn struct {
	bindDN, pass string
	ok           bool
	closed       bool
}

func (f *fakeConn) Bind(dn, password string) error {
	if !f.ok {
		return context.DeadlineExceeded // 任意错误
	}
	f.bindDN, f.pass = dn, password
	return nil
}
func (f *fakeConn) Close() error { f.closed = true; return nil }

func TestLDAP_Success(t *testing.T) {
	var conn *fakeConn
	SetLDAPDial(func(ctx context.Context, url string, useTLS bool) (ldapConn, error) {
		conn = &fakeConn{ok: true}
		return conn, nil
	})
	SetLDAPBind(func(c ldapConn, dn, password string) error { return c.Bind(dn, password) })
	defer func() { SetLDAPDial(nil); SetLDAPBind(nil) }()

	p := &LDAPProvider{Cfg: Config{
		Mode: ModeLDAP, LDAPURL: "ldap://dir.internal:389",
		LDAPBindDN: "uid=%s,ou=people,dc=prime,dc=cn", LDAPBaseDN: "dc=prime,dc=cn",
	}}
	res, err := p.Authenticate(context.Background(), "liutao", "secret")
	if err != nil {
		t.Fatalf("LDAP 认证失败: %v", err)
	}
	if res.Subject != "uid=liutao,ou=people,dc=prime,dc=cn" {
		t.Errorf("Subject 错误: %s", res.Subject)
	}
	if res.Source != "ldap" {
		t.Errorf("source: %s", res.Source)
	}
	if conn.pass != "secret" || conn.bindDN != res.Subject {
		t.Errorf("bind 参数错误: dn=%s", conn.bindDN)
	}
	if !conn.closed {
		t.Error("连接应关闭")
	}
}

func TestLDAP_BindFail(t *testing.T) {
	SetLDAPDial(func(ctx context.Context, url string, useTLS bool) (ldapConn, error) {
		return &fakeConn{ok: true}, nil
	})
	SetLDAPBind(func(c ldapConn, dn, password string) error {
		return &authError{"invalid credentials"}
	})
	defer func() { SetLDAPDial(nil); SetLDAPBind(nil) }()

	p := &LDAPProvider{Cfg: Config{Mode: ModeLDAP, LDAPURL: "ldap://x", LDAPBindDN: "uid=%s"}}
	_, err := p.Authenticate(context.Background(), "bad", "pw")
	if err == nil || !strings.Contains(err.Error(), "认证失败") {
		t.Errorf("bind 失败应明确报错: %v", err)
	}
}

type authError struct{ msg string }

func (e *authError) Bind(dn, password string) error { return e }
func (e *authError) Close() error                   { return nil }
func (e *authError) Error() string                  { return e.msg }

func TestLDAP_EmptyCreds(t *testing.T) {
	p := &LDAPProvider{Cfg: Config{Mode: ModeLDAP}}
	if _, err := p.Authenticate(context.Background(), "", ""); err == nil {
		t.Error("空凭证应报错")
	}
}

// ---------- OIDC（httptest issuer） ----------

func newFakeOIDC(t *testing.T, expOK bool) (*OIDCProvider, string) {
	var tokenResp []byte
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"authorization_endpoint": srv.URL + "/auth",
				"token_endpoint":         srv.URL + "/token",
				"jwks_uri":               srv.URL + "/jwks",
			})
		case r.URL.Path == "/token":
			if r.ParseForm() != nil || r.Form.Get("code") != "good-code" {
				w.WriteHeader(400)
				return
			}
			_, _ = w.Write(tokenResp)
		}
	}))
	t.Cleanup(srv.Close)

	var claims map[string]any
	if expOK {
		claims = map[string]any{
			"sub": "user-123", "name": "刘涛", "email": "liutao@prime.cn",
			"exp": time.Now().Add(time.Hour).Unix(), "iss": srv.URL, "groups": []string{"admins", "sre"},
		}
	} else {
		claims = map[string]any{"sub": "u", "exp": time.Now().Add(-time.Hour).Unix()}
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	payload := base64.RawURLEncoding.EncodeToString(mustJSON(claims))
	tokenResp = []byte(`{"id_token":"` + header + "." + payload + ".sig\"}")

	p := &OIDCProvider{Cfg: Config{
		Mode: ModeOIDC, OIDCIssuer: srv.URL, OIDCClientID: "pime-console",
	}}
	return p, srv.URL
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestOIDC_AuthURL(t *testing.T) {
	p, _ := newFakeOIDC(t, true)
	u, err := p.AuthURL("state-xyz")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u, "response_type=code") || !strings.Contains(u, "state=state-xyz") || !strings.Contains(u, "client_id=pime-console") {
		t.Errorf("AuthURL 参数缺失: %s", u)
	}
}

func TestOIDC_CodeExchange(t *testing.T) {
	p, issuer := newFakeOIDC(t, true)
	res, err := p.Authenticate(context.Background(), "", "good-code")
	if err != nil {
		t.Fatalf("code 换取失败: %v", err)
	}
	if res.Subject != "user-123" || res.DisplayName != "刘涛" || res.Email != "liutao@prime.cn" {
		t.Errorf("claims 错误: %+v", res)
	}
	if res.Source != "oidc" {
		t.Errorf("source: %s", res.Source)
	}
	// groups → RBAC 输入
	if len(res.Groups) != 2 || res.Groups[0] != "admins" {
		t.Errorf("groups: %v", res.Groups)
	}
	if !strings.HasPrefix(issuer, "http://127.0.0.1") {
		t.Errorf("issuer: %s", issuer)
	}
}

func TestOIDC_ExpiredToken(t *testing.T) {
	p, _ := newFakeOIDC(t, false)
	_, err := p.Authenticate(context.Background(), "", "good-code")
	if err == nil || !strings.Contains(err.Error(), "过期") {
		t.Errorf("过期 token 应报错: %v", err)
	}
}

func TestOIDC_BadCode(t *testing.T) {
	p, _ := newFakeOIDC(t, true)
	_, err := p.Authenticate(context.Background(), "", "bad-code")
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("bad code 应 400: %v", err)
	}
}

// ---------- Local ----------

func TestLocal(t *testing.T) {
	p := &LocalProvider{Keys: map[string]string{"pime-demo-2026": "demo"}}
	res, err := p.Authenticate(context.Background(), "pime-demo-2026", "")
	if err != nil || res.DisplayName != "demo" {
		t.Errorf("local: %+v err=%v", res, err)
	}
	if _, err := p.Authenticate(context.Background(), "wrong", ""); err == nil {
		t.Error("错误 Key 应拒绝")
	}
}

// ---------- Mode 判定 ----------

func TestModeConstants(t *testing.T) {
	if ModeLocal != "local" || ModeLDAP != "ldap" || ModeOIDC != "oidc" {
		t.Error("模式常量错误")
	}
}
