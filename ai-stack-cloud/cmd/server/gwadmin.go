package main

// gwadmin.go：网关 API Key / LoRA 回注适配器的控制台管理（SQLite 持久化 + cloudgw 运行期同步）。
//
// 语义：
//   - 启动时 -gw-keys / -gw-adapters 作为种子写入表（覆盖同名项），再全量从表加载建网关
//   - 控制台增删改 → 写表 + 立即对运行中网关生效（cloudgw.UpsertKey/DeleteKey/UpsertAdapter/DeleteAdapter）
//   - 网关未配置（-gw-keys 为空，gwHotRef.gw==nil）时操作返回明确错误

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"ai-stack-cloud/internal/cloudgw"
)

type gwAdminStore struct {
	db *sql.DB
	gw func() *cloudgw.Gateway
}

func newGWAdminStore(db *sql.DB, gw func() *cloudgw.Gateway) (*gwAdminStore, error) {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS gateway_keys (
	key TEXT PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	project TEXT NOT NULL DEFAULT '',
	rpm_limit INTEGER NOT NULL DEFAULT 0,
	tpm_limit INTEGER NOT NULL DEFAULT 0,
	concurrency INTEGER NOT NULL DEFAULT 0,
	monthly_token_quota INTEGER NOT NULL DEFAULT 0,
	model_allowlist TEXT NOT NULL DEFAULT '[]',
	created_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS gateway_adapters (
	adapter TEXT PRIMARY KEY,
	base_route TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT ''
);`); err != nil {
		return nil, err
	}
	// 旧库升级：gateway_keys 缺 org 列则补（orgusage 归因快照链源头）
	var colOrg string
	_ = db.QueryRow(`SELECT name FROM pragma_table_info('gateway_keys') WHERE name='org'`).Scan(&colOrg)
	if colOrg == "" {
		if _, err := db.Exec(`ALTER TABLE gateway_keys ADD COLUMN org TEXT NOT NULL DEFAULT ''`); err != nil {
			return nil, err
		}
	}
	// 旧库升级：gateway_keys 缺 model_allowlist 列则补（F-B-06 项目级 allowlist）
	var col string
	_ = db.QueryRow(`SELECT name FROM pragma_table_info('gateway_keys') WHERE name='model_allowlist'`).Scan(&col)
	if col == "" {
		if _, err := db.Exec(`ALTER TABLE gateway_keys ADD COLUMN model_allowlist TEXT NOT NULL DEFAULT '[]'`); err != nil {
			return nil, err
		}
	}
	return &gwAdminStore{db: db, gw: gw}, nil
}

// keyID Key 的稳定短标识（sha256 前 12 hex；列表/删除用，不泄露明文）。
func keyID(k string) string {
	sum := sha256.Sum256([]byte(k))
	return hex.EncodeToString(sum[:])[:12]
}

func maskKey(k string) string {
	if len(k) <= 10 {
		return strings.Repeat("•", len(k))
	}
	return k[:6] + "…" + k[len(k)-4:]
}

func (s *gwAdminStore) upsertKeyRow(k cloudgw.KeyConfig) error {
	allowJSON, _ := json.Marshal(k.ModelAllowlist)
	_, err := s.db.Exec(`INSERT INTO gateway_keys (key,name,project,rpm_limit,tpm_limit,concurrency,monthly_token_quota,model_allowlist,org,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET name=excluded.name, project=excluded.project, rpm_limit=excluded.rpm_limit,
			tpm_limit=excluded.tpm_limit, concurrency=excluded.concurrency, monthly_token_quota=excluded.monthly_token_quota,
			model_allowlist=excluded.model_allowlist, org=excluded.org`,
		k.Key, k.Name, k.Project, k.RPMLimit, k.TPMLimit, k.Concurrency, k.MonthlyTokenQuota, string(allowJSON), k.Org, time.Now().UTC().Format(time.RFC3339))
	return err
}

// seed 启动种子：flags 的 key/adapter 覆盖写入表（幂等）。
func (s *gwAdminStore) seed(keys []cloudgw.KeyConfig, adapters map[string]string) error {
	for _, k := range keys {
		if k.Key == "" {
			continue
		}
		if err := s.upsertKeyRow(k); err != nil {
			return err
		}
	}
	for a, b := range adapters {
		if _, err := s.db.Exec(`INSERT INTO gateway_adapters (adapter,base_route,created_at) VALUES (?,?,?)
			ON CONFLICT(adapter) DO UPDATE SET base_route=excluded.base_route`, a, b, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}
	return nil
}

func (s *gwAdminStore) loadKeys() ([]cloudgw.KeyConfig, error) {
	rows, err := s.db.Query(`SELECT key,name,project,rpm_limit,tpm_limit,concurrency,monthly_token_quota,model_allowlist,org FROM gateway_keys ORDER BY name,key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cloudgw.KeyConfig
	for rows.Next() {
		var k cloudgw.KeyConfig
		var allow, org string
		if err := rows.Scan(&k.Key, &k.Name, &k.Project, &k.RPMLimit, &k.TPMLimit, &k.Concurrency, &k.MonthlyTokenQuota, &allow, &org); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(allow), &k.ModelAllowlist)
		k.Org = org
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *gwAdminStore) loadAdapters() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT adapter,base_route FROM gateway_adapters`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		out[a] = b
	}
	return out, rows.Err()
}

func (s *gwAdminStore) gwOrErr() (*cloudgw.Gateway, error) {
	g := s.gw()
	if g == nil {
		return nil, fmt.Errorf("网关未启用（server 未配置 -gw-keys）")
	}
	return g, nil
}

// ListKeys 列表（key 脱敏返回，不暴露明文）。
func (s *gwAdminStore) ListKeys() (any, error) {
	keys, err := s.loadKeys()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{
			"key_id": keyID(k.Key), "key_masked": maskKey(k.Key), "name": k.Name, "project": k.Project,
			"rpm_limit": k.RPMLimit, "tpm_limit": k.TPMLimit, "concurrency": k.Concurrency,
			"monthly_token_quota": k.MonthlyTokenQuota,
		})
	}
	return out, nil
}

// UpsertKey 新增/更新 Key（写表 + 运行期生效）。
func (s *gwAdminStore) UpsertKey(raw []byte) (any, error) {
	var k cloudgw.KeyConfig
	if err := json.Unmarshal(raw, &k); err != nil {
		return nil, err
	}
	if strings.TrimSpace(k.Key) == "" {
		return nil, fmt.Errorf("key 必填")
	}
	if k.Name == "" {
		k.Name = maskKey(k.Key)
	}
	g, err := s.gwOrErr()
	if err != nil {
		return nil, err
	}
	if err := g.UpsertKey(k); err != nil {
		return nil, err
	}
	if err := s.upsertKeyRow(k); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "key_masked": maskKey(k.Key), "name": k.Name}, nil
}

// DeleteKey 删除 Key（写表 + 运行期移除）。参数可为明文 key 或 key_id（sha256 前 12 hex）。
func (s *gwAdminStore) DeleteKey(idOrKey string) error {
	if idOrKey == "" {
		return fmt.Errorf("key 必填")
	}
	g, err := s.gwOrErr()
	if err != nil {
		return err
	}
	keys, err := s.loadKeys()
	if err != nil {
		return err
	}
	target := ""
	for _, k := range keys {
		if k.Key == idOrKey || keyID(k.Key) == idOrKey {
			target = k.Key
			break
		}
	}
	if target == "" {
		return fmt.Errorf("Key 不存在（%s）", idOrKey)
	}
	_ = g.DeleteKey(target)
	_, err = s.db.Exec(`DELETE FROM gateway_keys WHERE key=?`, target)
	return err
}

// ListAdapters 列出 LoRA 回注映射（按 adapter 排序）。
func (s *gwAdminStore) ListAdapters() (any, error) {
	m, err := s.loadAdapters()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(m))
	for a := range m {
		names = append(names, a)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, a := range names {
		out = append(out, map[string]any{"adapter": a, "base": m[a]})
	}
	return out, nil
}

// UpsertAdapter 注册/更新 adapter → 基模型路由（基路由必须存在于网关）。
func (s *gwAdminStore) UpsertAdapter(raw []byte) (any, error) {
	var body struct {
		Adapter string `json:"adapter"`
		Base    string `json:"base"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	g, err := s.gwOrErr()
	if err != nil {
		return nil, err
	}
	if err := g.UpsertAdapter(body.Adapter, body.Base); err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(`INSERT INTO gateway_adapters (adapter,base_route,created_at) VALUES (?,?,?)
		ON CONFLICT(adapter) DO UPDATE SET base_route=excluded.base_route`, body.Adapter, body.Base, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "adapter": body.Adapter, "base": body.Base}, nil
}

// DeleteAdapter 删除 adapter 回注。
func (s *gwAdminStore) DeleteAdapter(adapter string) error {
	if adapter == "" {
		return fmt.Errorf("adapter 必填")
	}
	g, err := s.gwOrErr()
	if err != nil {
		return err
	}
	_ = g.DeleteAdapter(adapter)
	_, err = s.db.Exec(`DELETE FROM gateway_adapters WHERE adapter=?`, adapter)
	return err
}

// atoiDefault 字符串转 int（失败回默认值；query 参数解析用）。
func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
	}
	return n
}
