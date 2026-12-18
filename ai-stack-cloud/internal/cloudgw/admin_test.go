package cloudgw

// admin_test.go：权重热更语义（两 target 灰度/回滚/多 target 分摊/总量保护/并发安全）。

import (
	"strings"
	"sync"
	"testing"
)

func newGwForAdmin(t *testing.T) *Gateway {
	t.Helper()
	g, err := New(&Config{
		Keys:   []KeyConfig{{Key: "k", Name: "n", Project: "p"}},
		Routes: map[string][]Target{"r": {{Model: "baseline", Weight: 100, URL: "http://u1"}, {Model: "canary", Weight: 0, URL: "http://u2"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func weights(g *Gateway, route string) map[string]int {
	s, err := g.RouteWeightsSnapshot(route)
	if err != nil {
		panic(err)
	}
	return s
}

func TestSetRouteWeightsGraySteps(t *testing.T) {
	g := newGwForAdmin(t)
	steps := []int{5, 25, 50, 100}
	for _, w := range steps {
		if err := g.SetRouteWeights("r", "canary", w, 100-w); err != nil {
			t.Fatalf("推进 %d%%: %v", w, err)
		}
		got := weights(g, "r")
		if got["canary"] != w || got["baseline"] != 100-w {
			t.Errorf("步进 %d%%: 得到 %v", w, got)
		}
	}
	// 回滚：对调
	if err := g.SetRouteWeights("r", "canary", 0, 100); err != nil {
		t.Fatalf("回滚: %v", err)
	}
	got := weights(g, "r")
	if got["canary"] != 0 || got["baseline"] != 100 {
		t.Errorf("回滚后 %v", got)
	}
}

func TestSetRouteWeightsValidation(t *testing.T) {
	g := newGwForAdmin(t)
	if err := g.SetRouteWeights("ghost", "canary", 5, 95); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Errorf("未知路由应报错: %v", err)
	}
	// newModel 不在基线 targets 中：旧版报「无 model」，现按多部署灰度登记叠加层
	//（canary_test.go 专项覆盖）；这里验证自引用拒绝。
	if err := g.SetRouteWeights("r", "r", 5, 95); err == nil || !strings.Contains(err.Error(), "自引用") {
		t.Errorf("灰度 model 与路由同名应报自引用错误: %v", err)
	}
	if err := g.SetRouteWeights("r", "canary", -1, 101); err == nil || !strings.Contains(err.Error(), "0-100") {
		t.Errorf("越界权重应报错: %v", err)
	}
	// 无效构造已不可能：oldWeight 分摊/接管保证调用后总量 ≥ max(new+old 有处可去)。
	// 验证等价场景：canary 0→0（无变化成功），路由保持原状
	if err := g.SetRouteWeights("r", "canary", 0, 0); err != nil {
		t.Errorf("0→0 无操作应成功: %v", err)
	}
	got := weights(g, "r")
	if got["baseline"] != 100 || got["canary"] != 0 {
		t.Errorf("路由应保持原状: %v", got)
	}
}

func TestSetRouteWeightsMultiTarget(t *testing.T) {
	g, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k", Name: "n", Project: "p"}},
		Routes: map[string][]Target{"r": {{Model: "v1", Weight: 60, URL: "u"}, {Model: "v2", Weight: 40, URL: "u"}, {Model: "v3", Weight: 0, URL: "u"}}},
	}, nil)
	// v3 → 50%，其余 50 按 60:40 分摊 → v1=30, v2=20
	if err := g.SetRouteWeights("r", "v3", 50, 50); err != nil {
		t.Fatal(err)
	}
	got := weights(g, "r")
	if got["v3"] != 50 || got["v1"] != 30 || got["v2"] != 20 {
		t.Errorf("三 target 分摊错误: %v", got)
	}
	// 快照恢复
	snap := map[string]int{"v1": 60, "v2": 40, "v3": 0}
	if err := g.ResetRoute("r", snap); err != nil {
		t.Fatal(err)
	}
	got = weights(g, "r")
	if got["v1"] != 60 || got["v2"] != 40 || got["v3"] != 0 {
		t.Errorf("ResetRoute 后 %v", got)
	}
}

func TestPickTargetConcurrentWithHotUpdate(t *testing.T) {
	// 并发选路 + 热更：无 data race、无 panic（-race 下跑）
	g := newGwForAdmin(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_, _ = g.pickTarget("r")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			_ = g.SetRouteWeights("r", "canary", j%2*5, 100-j%2*5)
		}
	}()
	wg.Wait()
}
