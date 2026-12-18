package cloudgw

// canary_test.go：多部署灰度叠加层语义（登记/委托/回落/回滚/与 SetRouteTargets 解耦/并发）。
//
// 场景对齐生产拓扑：
//   - 基线 Deployment "med"（路由 med，targets=其 running 副本，vLLM served-model=med）
//   - 灰度 Deployment "med-v2"（路由 med-v2，targets=其 running 副本）
//   - 发布控制器：SetRouteWeights("med", "med-v2", w, 100-w) 步进放量
//   - 请求 model=med：w% 概率落到 med-v2 的副本；(100-w)% 落 med 基线副本

import (
	"strings"
	"sync"
	"testing"
)

// newCanaryGw 构造基线路由 r（baseline 副本）+ 灰度部署路由 canary-dep（其副本）。
func newCanaryGw(t *testing.T) *Gateway {
	t.Helper()
	g, err := New(&Config{
		Keys: []KeyConfig{{Key: "k", Name: "n", Project: "p"}},
		Routes: map[string][]Target{
			"r":           {{Model: "baseline", Weight: 100, URL: "http://base:1"}},
			"canary-dep":  {{Model: "canary-dep", Weight: 100, URL: "http://canary:1"}},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestCanaryOverlayRegisterAndDelegate(t *testing.T) {
	g := newCanaryGw(t)
	// 登记叠加：newModel 不在基线 targets → 叠加登记，基线不动
	if err := g.SetRouteWeights("r", "canary-dep", 30, 70); err != nil {
		t.Fatalf("登记叠加: %v", err)
	}
	base := weights(g, "r")
	if base["baseline"] != 100 {
		t.Errorf("基线 targets 不应被改动: %v", base)
	}
	snap, _ := g.RouteWeightsSnapshot("r")
	if snap["canary-dep"] != 30 {
		t.Errorf("快照应含叠加项 canary-dep=30: %v", snap)
	}
	// 委托：抽中灰度份额 → target 是灰度部署自己的副本（model=canary-dep 的 target 值）
	// 用 100% 权重消除随机性验证委托语义
	if err := g.SetRouteWeights("r", "canary-dep", 100, 0); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for i := 0; i < 50; i++ {
		tp, err := g.pickTarget("r")
		if err != nil {
			t.Fatalf("pickTarget: %v", err)
		}
		seen[tp.URL]++
	}
	if seen["http://canary:1"] != 50 {
		t.Errorf("100%% 灰度应全部委托到灰度部署副本: %v", seen)
	}
	// 回滚 w=0：叠加项删除，流量回基线
	if err := g.SetRouteWeights("r", "canary-dep", 0, 100); err != nil {
		t.Fatalf("回滚: %v", err)
	}
	snap, _ = g.RouteWeightsSnapshot("r")
	if _, ok := snap["canary-dep"]; ok {
		t.Errorf("回滚后叠加项应删除: %v", snap)
	}
	seen = map[string]int{}
	for i := 0; i < 20; i++ {
		tp, _ := g.pickTarget("r")
		seen[tp.URL]++
	}
	if seen["http://base:1"] != 20 {
		t.Errorf("回滚后应全部落基线: %v", seen)
	}
}

func TestCanaryFallbackToBaseline(t *testing.T) {
	g := newCanaryGw(t)
	// 灰度部署缩到 0：其路由被删除 → 委托不可用 → 回落基线（服务连续性）
	if err := g.SetRouteWeights("r", "canary-dep", 50, 50); err != nil {
		t.Fatal(err)
	}
	if err := g.DeleteRoute("canary-dep"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		tp, err := g.pickTarget("r")
		if err != nil {
			t.Fatalf("回落失败: %v", err)
		}
		if tp.URL != "http://base:1" {
			t.Errorf("灰度路由缺失应全落基线: %v", tp)
		}
	}
	// 自引用拒绝
	if err := g.SetRouteWeights("r", "r", 10, 90); err == nil || !strings.Contains(err.Error(), "自引用") {
		t.Errorf("自引用应拒绝: %v", err)
	}
	// 未知路由拒绝
	if err := g.SetRouteWeights("ghost", "x", 10, 90); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Errorf("未知路由应拒绝: %v", err)
	}
}

func TestCanaryDecoupledFromSetRouteTargets(t *testing.T) {
	// 核心解耦验收：基线 Deployment Reconcile 全量替换自己的 targets，叠加项不受影响
	g := newCanaryGw(t)
	if err := g.SetRouteWeights("r", "canary-dep", 25, 75); err != nil {
		t.Fatal(err)
	}
	// 基线扩容（Reconcile：整体替换 targets，副本 endpoint 变化）
	if err := g.SetRouteTargets("r", []Target{
		{Model: "baseline", Weight: 100, URL: "http://base:2"},
		{Model: "baseline", Weight: 100, URL: "http://base:3"},
	}); err != nil {
		t.Fatal(err)
	}
	snap, _ := g.RouteWeightsSnapshot("r")
	if snap["canary-dep"] != 25 || snap["baseline"] != 100 {
		t.Errorf("targets 替换后叠加项应保留: %v", snap)
	}
	seen := map[string]int{}
	for i := 0; i < 80; i++ {
		tp, _ := g.pickTarget("r")
		seen[tp.URL]++
	}
	if seen["http://base:2"]+seen["http://base:3"]+seen["http://canary:1"] != 80 {
		t.Errorf("流量应在新旧基线副本与灰度副本之间分配: %v", seen)
	}
	if seen["http://canary:1"] == 0 || seen["http://base:2"] == 0 {
		t.Errorf("灰度与扩容后基线都应有流量: %v", seen)
	}
	// 灰度部署自身扩缩容（endpoint 漂移）→ 委托自动跟随
	if err := g.SetRouteTargets("canary-dep", []Target{{Model: "canary-dep", Weight: 100, URL: "http://canary:9"}}); err != nil {
		t.Fatal(err)
	}
	tp, _ := g.pickTarget("r")
	_ = tp
	if err := g.SetRouteWeights("r", "canary-dep", 100, 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		tp, err := g.pickTarget("r")
		if err != nil {
			t.Fatal(err)
		}
		if tp.URL != "http://canary:9" {
			t.Errorf("委托应跟随灰度部署 endpoint 漂移: %v", tp)
		}
	}
}

func TestCanaryResetRouteRestoresSnapshot(t *testing.T) {
	g := newCanaryGw(t)
	if err := g.SetRouteWeights("r", "canary-dep", 40, 60); err != nil {
		t.Fatal(err)
	}
	snap, _ := g.RouteWeightsSnapshot("r") // {"baseline":100,"canary-dep":40}
	// 叠加加满
	_ = g.SetRouteWeights("r", "canary-dep", 100, 0)
	// 快照恢复（回滚）：基线 100、叠加回 40
	if err := g.ResetRoute("r", snap); err != nil {
		t.Fatal(err)
	}
	got, _ := g.RouteWeightsSnapshot("r")
	if got["canary-dep"] != 40 || got["baseline"] != 100 {
		t.Errorf("快照恢复应还原叠加项: %v", got)
	}
	// 快照里没有叠加 model（w 隐含 0）→ 恢复即清叠加
	snapNoCanary := map[string]int{"baseline": 100}
	if err := g.ResetRoute("r", snapNoCanary); err != nil {
		t.Fatal(err)
	}
	got, _ = g.RouteWeightsSnapshot("r")
	if _, ok := got["canary-dep"]; ok {
		t.Errorf("快照无灰度 model 时恢复应清叠加项: %v", got)
	}
}

func TestCanaryConcurrentWithPickAndTargets(t *testing.T) {
	// 并发：pickTarget / SetRouteWeights(叠加) / SetRouteTargets(基线 Reconcile) / 回滚
	g := newCanaryGw(t)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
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
			_ = g.SetRouteWeights("r", "canary-dep", j%2*25, 100-j%2*25)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			_ = g.SetRouteTargets("r", []Target{{Model: "baseline", Weight: 100, URL: "http://base:1"}})
		}
	}()
	wg.Wait()
}

func TestCanaryDistributionRough(t *testing.T) {
	// 25% 份额分布粗校验（1000 次抽样，容差 15%-35%）
	g := newCanaryGw(t)
	if err := g.SetRouteWeights("r", "canary-dep", 25, 75); err != nil {
		t.Fatal(err)
	}
	canary := 0
	for i := 0; i < 1000; i++ {
		tp, err := g.pickTarget("r")
		if err != nil {
			t.Fatal(err)
		}
		if tp.URL == "http://canary:1" {
			canary++
		}
	}
	if canary < 150 || canary > 350 {
		t.Errorf("25%% 灰度份额分布异常: %d/1000", canary)
	}
}
