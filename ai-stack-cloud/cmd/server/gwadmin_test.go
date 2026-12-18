package main

import (
	"path/filepath"
	"strings"
	"testing"

	"ai-stack-cloud/internal/cloudgw"
	"ai-stack-cloud/internal/store"
)

// gwadmin_test.go：网关 Key / Adapter 控制台管理存储（SQLite 持久化 + 运行期网关同步）。

func TestGWAdminStore(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	gw, err := cloudgw.New(&cloudgw.Config{Keys: []cloudgw.KeyConfig{{Key: "sk-flag-1", Name: "flag"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.SetRouteTargets("qwen", []cloudgw.Target{{Model: "qwen", Weight: 100, URL: "http://127.0.0.1:1"}}); err != nil {
		t.Fatal(err)
	}
	s, err := newGWAdminStore(st.DB, func() *cloudgw.Gateway { return gw })
	if err != nil {
		t.Fatal(err)
	}
	// flags 种子 → 加载
	if err := s.seed([]cloudgw.KeyConfig{{Key: "sk-flag-1", Name: "flag", RPMLimit: 60}}, map[string]string{"lora-a": "qwen"}); err != nil {
		t.Fatal(err)
	}
	keys, err := s.loadKeys()
	if err != nil || len(keys) != 1 || keys[0].RPMLimit != 60 {
		t.Fatalf("种子加载不对: %v %+v", err, keys)
	}
	if ad, _ := s.loadAdapters(); ad["lora-a"] != "qwen" {
		t.Fatalf("adapter 种子加载不对: %v", ad)
	}
	// 镜像 main 流程：seed → loadAdapters → cloudgw.New(Adapters: dbAdapters)（此处补挂到网关）
	if ad, _ := s.loadAdapters(); ad != nil {
		for a, b := range ad {
			if err := gw.UpsertAdapter(a, b); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 新增 Key：DB + 网关同时生效
	if _, err := s.UpsertKey([]byte(`{"key":"sk-new-1-abcdef","name":"新业务","project":"p2","rpm_limit":30}`)); err != nil {
		t.Fatal(err)
	}
	if gk := gw.ListKeys(); len(gk) != 2 {
		t.Fatalf("网关应有 2 个 Key，得到 %d", len(gk))
	}
	if keys, _ := s.loadKeys(); len(keys) != 2 {
		t.Fatalf("DB 应有 2 个 Key，得到 %d", len(keys))
	}
	// 列表：脱敏 + key_id，不含明文
	lv, _ := s.ListKeys()
	arr := lv.([]map[string]any)
	for _, m := range arr {
		km, _ := m["key_masked"].(string)
		if km == "sk-new-1-abcdef" || km == "sk-flag-1" {
			t.Errorf("列表不应含明文 key: %v", m)
		}
		if m["name"] == "新业务" && !strings.Contains(km, "…") {
			t.Errorf("长 key 应保留前6后4带省略号: %v", m)
		}
		if m["key_id"] == "" || m["key_id"] == nil {
			t.Errorf("应带 key_id: %v", m)
		}
	}
	// 按 key_id 删除
	if err := s.DeleteKey(keyID("sk-new-1-abcdef")); err != nil {
		t.Fatal(err)
	}
	if gk := gw.ListKeys(); len(gk) != 1 {
		t.Fatalf("删除后网关应剩 1 个 Key，得到 %d", len(gk))
	}
	if err := s.DeleteKey("no-such"); err == nil {
		t.Error("删除不存在的 Key 应报错")
	}
	// Adapter：注册 / 基路由不存在拒绝 / 删除
	if _, err := s.UpsertAdapter([]byte(`{"adapter":"lora-b","base":"qwen"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertAdapter([]byte(`{"adapter":"lora-c","base":"nope"}`)); err == nil {
		t.Error("基路由不存在应拒绝")
	}
	if err := s.DeleteAdapter("lora-b"); err != nil {
		t.Fatal(err)
	}
	if len(gw.ListAdapters()) != 1 {
		t.Errorf("删除后应只剩种子 adapter: %v", gw.ListAdapters())
	}
	// 网关未配置（gw nil）→ 明确错误
	s2, _ := newGWAdminStore(st.DB, func() *cloudgw.Gateway { return nil })
	if _, err := s2.UpsertKey([]byte(`{"key":"k"}`)); err == nil {
		t.Error("网关未配置应报错")
	}
	if _, err := s2.ListKeys(); err != nil {
		t.Errorf("列表（只读 DB）应可用: %v", err)
	}
}
