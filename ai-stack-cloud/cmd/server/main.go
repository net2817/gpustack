// ai-stack-cloud server：云端控制面主程序。
//
// 端口：
//   - :8090 控制面 API + 控制台（C13）+ agent 心跳（C01）+ 用量接收（E03 上游）
//   - :8091 统一推理网关（C04/C05）
//
// 装配：node.Registry（C01）→ sched.Scheduler（C02）→ queue.Queue（C03/C10）→
// modelctl.Repo（C07）→ jobs.Manager（C09）→ autoscaler（C06）→ router（C05）→ cloudgw（C04）。
package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ai-stack-cloud/internal/abtest"
	"ai-stack-cloud/internal/abuse"
	"ai-stack-cloud/internal/auth"
	"ai-stack-cloud/internal/autoscaler"
	"ai-stack-cloud/internal/billing"
	"ai-stack-cloud/internal/catalog"
	"ai-stack-cloud/internal/certs"
	"ai-stack-cloud/internal/cloudgw"
	"ai-stack-cloud/internal/console"
	"ai-stack-cloud/internal/datasets"
	"ai-stack-cloud/internal/deployment"
	"ai-stack-cloud/internal/drift"
	"ai-stack-cloud/internal/engineadapter"
	"ai-stack-cloud/internal/engines"
	"ai-stack-cloud/internal/evals"
	"ai-stack-cloud/internal/focus"
	"ai-stack-cloud/internal/hpo"
	"ai-stack-cloud/internal/insight"
	"ai-stack-cloud/internal/jobs"
	"ai-stack-cloud/internal/launcher"
	"ai-stack-cloud/internal/lora"
	"ai-stack-cloud/internal/manifest"
	"ai-stack-cloud/internal/modelctl"
	"ai-stack-cloud/internal/monitor"
	"ai-stack-cloud/internal/node"
	"ai-stack-cloud/internal/notify"
	"ai-stack-cloud/internal/orgusage"
	"ai-stack-cloud/internal/otelmap"
	"ai-stack-cloud/internal/queue"
	"ai-stack-cloud/internal/rbac"
	"ai-stack-cloud/internal/relay"
	"ai-stack-cloud/internal/release"
	"ai-stack-cloud/internal/router"
	"ai-stack-cloud/internal/sched"
	"ai-stack-cloud/internal/sources"
	"ai-stack-cloud/internal/store"
	"ai-stack-cloud/internal/trace"
	"ai-stack-cloud/internal/users"
	"strconv"
)

func main() {
	var (
		dbPath            = flag.String("db", "/data/ai-stack-cloud/cloud.db", "SQLite 路径")
		ctrlAddr          = flag.String("ctrl", ":8090", "控制面监听")
		gwAddr            = flag.String("gw", ":8091", "统一推理网关监听")
		modelPool         = flag.String("model-pool", "/data/ai-stack-cloud/models", "模型预下载池")
		adminKeys         = flag.String("admin-keys", "", "控制台管理 Key（逗号分隔）")
		gwRoutes          = flag.String("gw-routes", "", "网关路由 JSON：{路由名:[{model,weight,url}]}")
		gwKeys            = flag.String("gw-keys", "", "网关业务 Key JSON：[{key,name,project,rpm_limit}]")
		alertRulesJSON    = flag.String("alert-rules", "", "告警规则 JSON：[{name,series,op,threshold,severity}]")
		hfEndpoint        = flag.String("hf-endpoint", envOr("PIME_HF_ENDPOINT", "https://huggingface.co"), "HuggingFace 源端点（可换内网镜像，如 https://hf-mirror.com）")
		hfToken           = flag.String("hf-token", envOr("PIME_HF_TOKEN", ""), "HuggingFace Token（gated 仓库）")
		msEndpoint        = flag.String("ms-endpoint", envOr("PIME_MS_ENDPOINT", "https://modelscope.cn"), "ModelScope 端点")
		msToken           = flag.String("ms-token", envOr("PIME_MS_TOKEN", ""), "ModelScope Token（私有仓）")
		traceSample       = flag.Float64("trace-sample", envFloat("PIME_TRACE_SAMPLE", 1.0), "请求级 trace 采样率 0~1（默认全量）")
		traceRetentionH   = flag.Int("trace-retention-hours", envInt("PIME_TRACE_RETENTION_H", 72), "trace 保留窗口（小时）")
		catalogPath       = flag.String("catalog", envOr("PIME_CATALOG", ""), "模型目录 JSON（可选；默认内置种子）")
		tlsEnabled        = flag.Bool("tls", envOr("PIME_TLS", "") != "", "启用 TLS（自签 CA 自动签发，PRD §3.3）")
		tlsCertDir        = flag.String("tls-cert-dir", envOr("PIME_TLS_DIR", "/data/ai-stack-cloud/pki"), "PKI 目录（ca.crt/ca.key/server.crt/server.key）")
		tlsHosts          = flag.String("tls-hosts", envOr("PIME_TLS_HOSTS", "localhost"), "服务端证书 SAN 域名（逗号分隔）")
		tlsIPs            = flag.String("tls-ips", envOr("PIME_TLS_IPS", "127.0.0.1"), "服务端证书 SAN IP（逗号分隔）")
		notifyConfig      = flag.String("notify-config", envOr("PIME_NOTIFY_CONFIG", ""), "告警通知配置 JSON：{channels:[{type,url,secret}]}（D3）")
		relayEnabled      = flag.Bool("relay", envOr("PIME_RELAY", "") != "", "启用院内前置机中转（B4：/pime/* 反代到云端）")
		relayToken        = flag.String("relay-token", envOr("PIME_RELAY_TOKEN", ""), "relay token（与院端 relay.token_file 同源；空=不校验）")
		relayCloudURL     = flag.String("relay-cloud-url", envOr("PIME_RELAY_CLOUD", "http://127.0.0.1:8090"), "中转目标云端地址（默认本控制面）")
		relayCACert       = flag.String("relay-ca-cert", envOr("PIME_RELAY_CA", ""), "云端自签 CA 路径（relay → https 云端时必配，否则反代与 healthz 永远失败）")
		authMode          = flag.String("auth-mode", envOr("PIME_AUTH_MODE", "local"), "认证模式 local/ldap/oidc（A1）")
		ldapURL           = flag.String("ldap-url", envOr("PIME_LDAP_URL", "ldap://127.0.0.1:389"), "LDAP 目录地址")
		ldapBindDN        = flag.String("ldap-bind-dn", envOr("PIME_LDAP_BIND_DN", "uid=%s,ou=people,dc=prime,dc=cn"), "LDAP bind DN 模板（%s=用户名）")
		ldapBaseDN        = flag.String("ldap-base-dn", envOr("PIME_LDAP_BASE_DN", ""), "LDAP 基 DN")
		oidcIssuer        = flag.String("oidc-issuer", envOr("PIME_OIDC_ISSUER", ""), "OIDC issuer（https）")
		oidcClientID      = flag.String("oidc-client-id", envOr("PIME_OIDC_CLIENT_ID", "pime-console"), "OIDC client id")
		oidcSecret        = flag.String("oidc-client-secret", envOr("PIME_OIDC_CLIENT_SECRET", ""), "OIDC client secret")
		oidcRedirect      = flag.String("oidc-redirect", envOr("PIME_OIDC_REDIRECT", "http://127.0.0.1:8090/console"), "OIDC 回调")
		loraPool          = flag.String("lora-pool", "/data/ai-stack-cloud/lora", "LoRA adapter 权重池")
		gwAdapters        = flag.String("gw-adapters", envOr("PIME_GW_ADAPTERS", ""), "网关 LoRA 回注 JSON：{adapter名:基模型路由名}")
		launcherKind      = flag.String("launcher", envOr("PIME_LAUNCHER", "none"), "任务运行时：none（占位报错）/ docker / k8s")
		depLauncherKind   = flag.String("dep-launcher", envOr("PIME_DEP_LAUNCHER", "docker"), "Deployment 副本运行时：docker（docker CLI，DOCKER_HOST=ssh://节点）/ k8s（kubectl Pod）")
		engineOTLPHTTP    = flag.String("engine-otlp-http", envOr("PIME_ENGINE_OTLP_HTTP", ":8092"), "引擎 OTLP HTTP 接收端口（明文，仅内网；空=禁用）")
		evalEndpoint      = flag.String("eval-endpoint", envOr("PIME_EVAL_ENDPOINT", ""), "D2 评测目标端点（OpenAI 兼容全路径）")
		evalAPIKey        = flag.String("eval-api-key", envOr("PIME_EVAL_KEY", ""), "评测用 API Key（走网关则全链路生效）")
		evalJudgeEndpoint = flag.String("eval-judge-endpoint", envOr("PIME_EVAL_JUDGE", ""), "LLM-as-Judge 端点（空=仅精确/包含匹配）")
		evalJudgeModel    = flag.String("eval-judge-model", envOr("PIME_EVAL_JUDGE_MODEL", ""), "Judge 模型名")
		rbacAdminGroups   = flag.String("rbac-admin-groups", envOr("PIME_RBAC_ADMIN", "pime-admins"), "RBAC：admin 角色组名片段（逗号分隔）")
		rbacSREGroups     = flag.String("rbac-sre-groups", envOr("PIME_RBAC_SRE", "pime-sre"), "RBAC：sre 角色组名片段")
		rbacDevGroups     = flag.String("rbac-dev-groups", envOr("PIME_RBAC_DEV", "biz-dev"), "RBAC：developer 角色组名片段")
		k8sNamespace      = flag.String("k8s-namespace", envOr("PIME_K8S_NS", "pime"), "k8s Launcher 目标 namespace")
	)
	flag.Parse()

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("打开数据库 %s: %v", *dbPath, err)
	}
	defer func() { _ = st.Close() }()

	reg := node.New(st.DB)
	sch := sched.New(reg, st.DB)
	q := queue.New(st.DB)
	repo := modelctl.NewRepo(st.DB, *modelPool)
	// 远程模型源：hf://（可指内网镜像）+ ms:// + s3://（AWS_* 环境变量）经 internal/sources；file:// 走本地复制
	repo.Fetcher = modelctl.SourcesFetcher(sources.Options{
		HFEndpoint: *hfEndpoint,
		HFToken:    *hfToken,
		MSEndpoint: *msEndpoint,
		MSToken:    *msToken,
	})
	mon, err := monitor.NewStore(st.DB)
	if err != nil {
		log.Fatalf("监控存储初始化: %v", err)
	}
	// D3 告警通知：--notify-config 配置后，Ingest 触发的告警外推 webhook/IM
	var notifier *notify.Notifier
	if *notifyConfig != "" {
		raw, err := os.ReadFile(*notifyConfig)
		if err != nil {
			log.Fatalf("读取通知配置: %v", err)
		}
		nc, err := notify.Load(raw)
		if err != nil {
			log.Fatalf("通知配置解析: %v", err)
		}
		notifier = notify.New(*nc)
		log.Printf("告警通知已启用：%d 通道", len(nc.Channels))
	}
	_ = sch
	_ = repo

	// ---------- A3 TLS：自签 CA + 服务端证书（幂等）+ 信任导出 ----------
	var tlsCfg *tls.Config
	var pkiBundle *certs.Bundle
	if *tlsEnabled {
		pkiBundle, err = certs.EnsureCA(*tlsCertDir)
		if err != nil {
			log.Fatalf("PKI 初始化: %v", err)
		}
		hosts := splitComma(*tlsHosts)
		ips := splitComma(*tlsIPs)
		if err := pkiBundle.EnsureServerCert(hosts, ips, 825); err != nil {
			log.Fatalf("服务端证书签发: %v", err)
		}
		tlsCfg, err = pkiBundle.TLSServerConfig()
		if err != nil {
			log.Fatalf("TLS 配置加载: %v", err)
		}
		log.Printf("TLS 已启用：CA=%s 服务端证书 SAN hosts=%v ips=%v（NotAfter %s）",
			pkiBundle.CACert, hosts, ips, pkiBundle.NotAfter.Format("2006-01-02"))
	}

	// ---------- C01：agent 心跳 + 失联扫描 ----------
	mux := http.NewServeMux()
	// A3：信任导出（院端 certs/cloud-ca.crt 即此文件；无需鉴权，公钥材料）
	// ---------- B4 院内前置机中转（可选） ----------
	if *relayEnabled {
		var caPEM []byte
		if *relayCACert != "" {
			var err error
			caPEM, err = os.ReadFile(*relayCACert)
			if err != nil {
				log.Fatalf("relay CA 证书读取: %v", err)
			}
		}
		rs, err := relay.NewWithCA(*relayCloudURL, *relayToken, filepath.Join(*tlsCertDir, "relay.db"), caPEM)
		if err != nil {
			log.Fatalf("relay 初始化: %v", err)
		}
		defer func() { _ = rs.Close() }()
		relaySrv := rs
		_ = relaySrv
		relayH := rs.Handler()
		mux.Handle("/pime/", relayH)
		mux.Handle("/relay/healthz", relayH)
		mux.Handle("/relay/cache-log", relayH)
		log.Printf("前置机中转已启用：/pime/* → %s（token 校验=%v）", *relayCloudURL, *relayToken != "")
	}

	mux.HandleFunc("/api/v1/pki/ca.crt", func(w http.ResponseWriter, r *http.Request) {
		if pkiBundle == nil {
			http.Error(w, "TLS 未启用", 404)
			return
		}
		pem, err := pkiBundle.TrustBundlePEM()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		_, _ = w.Write(pem)
	})
	// 运维端点：healthz + Prometheus 文本 /metrics（12-17 外部核对补缺）
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		rows, err := st.DB.Query(`SELECT series, value FROM metrics ORDER BY series, ts`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		for rows.Next() {
			var series string
			var val float64
			_ = rows.Scan(&series, &val)
			metric := strings.NewReplacer("/", "_", ".", "_").Replace(series)
			_, _ = fmt.Fprintf(w, "%s %g\n", metric, val)
		}
	})
	mux.HandleFunc("/agent/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var n node.Node
		if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
			http.Error(w, "body 无效: "+err.Error(), 400)
			return
		}
		if err := reg.Heartbeat(n); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(200)
	})
	mux.HandleFunc("/agent/nodes", func(w http.ResponseWriter, r *http.Request) {
		labels := map[string]string{}
		for k, vs := range r.URL.Query() {
			if len(vs) > 0 {
				labels[k] = vs[0]
			}
		}
		nodes, err := reg.List(labels)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, nodes)
	})

	// ---------- E03 上游：院端用量接收（batch + heartbeat）----------
	mux.HandleFunc("/api/v1/usage/batch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TenantID string `json:"tenant_id"`
			Events   []struct {
				Ts              string `json:"ts"`
				Model           string `json:"model"`
				APIKeyID        string `json:"api_key_id"`
				PromptTokens    int64  `json:"prompt_tokens"`
				CompletionToken int64  `json:"completion_tokens"`
				CachedTokens    int64  `json:"cached_tokens"`
				Requests        int64  `json:"requests"`
				ErrorCode       string `json:"error_code"`
			} `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		tx, err := st.DB.Begin()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		for _, e := range body.Events {
			_, err := tx.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests, error_code)
				VALUES (?,?,?,?,?,?,?,?,?,?)`,
				e.Ts, "edge", e.Model, e.APIKeyID, body.TenantID, e.PromptTokens, e.CompletionToken, e.CachedTokens, e.Requests, e.ErrorCode)
			if err != nil {
				_ = tx.Rollback()
				http.Error(w, err.Error(), 500)
				return
			}
		}
		if err := tx.Commit(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(200)
	})
	mux.HandleFunc("/api/v1/usage/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TenantID string `json:"tenant_id"`
			TS       string `json:"ts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// 心跳记录为节点台账（tenant 即院端节点）
		_ = reg.Heartbeat(node.Node{ID: "tenant-" + body.TenantID, Hostname: body.TenantID, Mode: "baremetal"})
		w.WriteHeader(200)
	})

	// ---------- C11：监控（指标推送 + 查询 + 告警）----------
	alertRules := []monitor.Rule{}
	if *alertRulesJSON != "" {
		if err := json.Unmarshal([]byte(*alertRulesJSON), &alertRules); err != nil {
			log.Fatalf("alert-rules 解析: %v", err)
		}
	}
	mux.HandleFunc("/api/v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		// D3：fired 外推在 Ingest 之后统一处理（见下方 notifyFired）
		var pts []monitor.Point
		if err := json.NewDecoder(r.Body).Decode(&pts); err != nil {
			http.Error(w, "body 无效: "+err.Error(), 400)
			return
		}
		fired, err := mon.Ingest(pts, alertRules)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// D3：触发/恢复告警外推（notifier 配置时；异步不阻塞采集方）
		if notifier != nil && len(fired) > 0 {
			for _, a := range fired {
				na := notify.Alert{TS: a.TS, Rule: a.Rule, Series: a.Series, Value: a.Value,
					Threshold: a.Threshold, Severity: a.Severity, Message: a.Message}
				go func(na notify.Alert) {
					_ = notifier.Notify(context.Background(), na)
				}(na)
			}
		}
		writeJSON(w, map[string]any{"ingested": len(pts), "alerts": fired})
	})
	mux.HandleFunc("/api/v1/metrics/query", func(w http.ResponseWriter, r *http.Request) {
		qs := r.URL.Query()
		series := qs.Get("series")
		minutes := 60
		fmt.Sscanf(qs.Get("minutes"), "%d", &minutes)
		pts, err := mon.Query(series, time.Now().Add(-time.Duration(minutes)*time.Minute), time.Now().Add(time.Minute))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, pts)
	})
	mux.HandleFunc("/api/v1/metrics/series", func(w http.ResponseWriter, _ *http.Request) {
		series, err := mon.ListSeries()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, series)
	})
	mux.HandleFunc("/api/v1/alerts", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct{ Rule, Series string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if err := mon.ResolveAlert(body.Rule, body.Series); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			w.WriteHeader(200)
			return
		}
		alerts, err := mon.ActiveAlerts()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, alerts)
	})

	// gwHotRef：cloudgw 网关引用容器（网关创建晚于控制台构建，闭包经它取最新指针）
	gwHotRef := &struct{ gw *cloudgw.Gateway }{}
	// otelEndpoint：引擎 OTLP 上报端点（D1；网关配置时才有值，供 launcher 注入 env）
	var otelEndpoint string

	// 网关 Key / Adapter 控制台管理存储（SQLite 持久化；网关未配置时操作返回明确错误）
	gwStore, err := newGWAdminStore(st.DB, func() *cloudgw.Gateway { return gwHotRef.gw })
	if err != nil {
		log.Fatalf("网关管理存储初始化: %v", err)
	}

	// ---------- C08 灰度发布（Go 版并入） ----------
	relStore, err := release.NewStore(st.DB)
	if err != nil {
		log.Fatalf("发布存储初始化: %v", err)
	}
	releaseOrch := &release.Orchestrator{Store: relStore}
	// 观测源：monitor 系列（engine.p99/<route> 与 usage error 聚合）
	releaseOrch.Observer = monitorObserver{db: st.DB}

	// 权重：cloudgw 真热更（网关未配置时回落日志占位，发布单仍可编排演练）
	releaseOrch.Weights = gwHotWeights{ref: gwHotRef}
	if n, err := releaseOrch.RecoverOrphans(); err != nil {
		log.Printf("发布孤儿收尾失败: %v", err)
	} else if n > 0 {
		log.Printf("发布孤儿收尾: %d 个非终态发布已自动回滚（服务重启中断）", n)
	}
	log.Printf("发布控制器权重热更：已接线 cloudgw（SetRouteWeights；网关未配置时返回明确错误）")

	// ---------- A1 统一认证 Provider 构建（groups 供 A2 RBAC 映射） ----------
	var authProvider func(user, secret string) (string, string, error)
	authGroups := map[string][]string{} // subject → groups（登录时缓存；RBAC 查询用）
	switch *authMode {
	case "ldap":
		lp := &auth.LDAPProvider{Cfg: auth.Config{Mode: auth.ModeLDAP, LDAPURL: *ldapURL, LDAPBindDN: *ldapBindDN, LDAPBaseDN: *ldapBaseDN}}
		authProvider = func(user, secret string) (string, string, error) {
			res, err := lp.Authenticate(context.Background(), user, secret)
			if err != nil {
				return "", "", err
			}
			authGroups[res.Subject] = res.Groups
			return res.Subject, res.DisplayName, nil
		}
		log.Printf("认证模式: LDAP（%s）", *ldapURL)
	case "oidc":
		op := &auth.OIDCProvider{Cfg: auth.Config{Mode: auth.ModeOIDC, OIDCIssuer: *oidcIssuer, OIDCClientID: *oidcClientID, OIDCClientSecret: *oidcSecret, OIDCRedirectURL: *oidcRedirect}}
		authProvider = func(user, secret string) (string, string, error) {
			res, err := op.Authenticate(context.Background(), user, secret)
			if err != nil {
				return "", "", err
			}
			authGroups[res.Subject] = res.Groups
			return res.Subject, res.DisplayName, nil
		}
		log.Printf("认证模式: OIDC（%s）", *oidcIssuer)
	default:
		log.Printf("认证模式: local（静态管理 Key）")
	}

	// ---------- N-7：模型目录（内置种子 + 可选 catalog.json 叠加） ----------
	cat := catalog.Default()
	if *catalogPath != "" {
		if err := cat.LoadJSON(*catalogPath); err != nil {
			log.Fatalf("模型目录加载 %s: %v", *catalogPath, err)
		}
		log.Printf("模型目录：内置 %d 条 + 自定义（%s）", len(cat.Search("")), *catalogPath)
	}

	// ---------- N-5：trace 存储（控制面查询 + 网关采样共用） ----------
	var traceStore *trace.Store

	// ---------- N-6：LoRA adapter 注册表（控制台端点 + 引擎挂载参数共用） ----------
	loraReg, err := lora.NewRegistry(st.DB, *loraPool)
	if err != nil {
		log.Fatalf("LoRA 注册表初始化: %v", err)
	}
	loraReg.Fetcher = modelctl.SourcesFetcher(sources.Options{
		HFEndpoint: *hfEndpoint, HFToken: *hfToken,
		MSEndpoint: *msEndpoint, MSToken: *msToken,
	})
	// ---------- C13：控制台 ----------
	var adminKeyList []string
	for _, k := range splitComma(*adminKeys) {
		adminKeyList = append(adminKeyList, k)
	}
	// ---------- 计费（D-计费） ----------
	billingStore, err := billing.NewStore(st.DB)
	if err != nil {
		log.Fatalf("计费存储初始化: %v", err)
	}
	billingAdapt := &billing.SinkAdapter{Store: billingStore}
	// orgUsageStore 在下面定义——预算回调经闭包变量，装配后再赋值（orgBudgetRef 模式）

	// ---------- D2 质量评测 ----------
	evalStore, err := evals.NewStore(st.DB)
	if err != nil {
		log.Fatalf("评测存储初始化: %v", err)
	}
	evalRunner := &evals.Runner{}

	// ---------- A4 多用户/组织 + A2 RBAC 接线 ----------
	usersStore, err := users.NewStore(st.DB)
	if err != nil {
		log.Fatalf("用户存储初始化: %v", err)
	}
	roleBindings := &rbac.RoleBindings{
		AdminGroups:     splitComma(*rbacAdminGroups),
		SREGroups:       splitComma(*rbacSREGroups),
		DeveloperGroups: splitComma(*rbacDevGroups),
	}
	groupsFn := func(subject string) []string { return authGroups[subject] }
	jobLauncher := pickLauncher(*launcherKind, *k8sNamespace)
	// F-T-05 k8s 采集函数：kubectl 找到 job 的 Pod（label job-name=pime-job-<id>）后 exec cat。
	// nil = 非 k8s 形态（ticker 走 docker exec）。
	var k8sExecCat func(jobID string) ([]byte, error)
	// F-T-02 真机收口：k8s Job 终态探测（succeeded==completions → done）。
	// known=false = 探测不到（Job 被清）——跳过不误判。
	var k8sJobDone func(jobID string) (succeeded, known bool)
	if strings.EqualFold(*launcherKind, "k8s") {
		k8sExecCat = func(jobID string) ([]byte, error) {
			pod, perr := exec.Command("kubectl", "get", "pods", "-n", *k8sNamespace,
				"-l", "job-name=pime-"+jobID, "-o", "jsonpath={.items[0].metadata.name}").Output()
			if perr != nil || len(pod) == 0 {
				return nil, fmt.Errorf("job pod 未找到: %s", jobID)
			}
			return exec.Command("kubectl", "exec", "-n", *k8sNamespace, string(pod),
				"--", "cat", "/workspace/train_metrics.jsonl").Output()
		}
		k8sJobDone = func(jobID string) (bool, bool) {
			// k8s Job 名 = pime-<jobID>（launcher plan.go k8sJobName；jobID 已带 job- 前缀）
			out, err := exec.Command("kubectl", "get", "job", "pime-"+jobID, "-n", *k8sNamespace,
				"-o", "jsonpath={.status.succeeded} {.spec.completions}").Output()
			if err != nil || len(out) == 0 {
				return false, false // Job 不存在（已清）——不误判
			}
			var succ, comp int
			if _, serr := fmt.Sscanf(string(out), "%d %d", &succ, &comp); serr != nil {
				return false, false
			}
			return comp > 0 && succ >= comp, true
		}
	}
	// D1：launcher 支持 OTEL 时注入引擎上报端点（接口断言，不破坏 Launcher 契约）
	if epSetter, ok := jobLauncher.(interface{ SetOTELEndpoint(string) }); ok && otelEndpoint != "" {
		epSetter.SetOTELEndpoint(otelEndpoint)
	}
	// ---------- orgusage（企业级用量日聚合 + 组织成员/组；参考 GPUStack 官方 model_usages 语义）----------
	orgUsageStore, err := orgusage.NewStore(st.DB)
	if err != nil {
		log.Fatalf("orgusage 存储初始化: %v", err)
	}
	// ---------- HPO sweep 存储（F-H-01；trial jobs 走 jobs 面提交） ----------
	hpoStore, err := hpo.NewStore(st.DB)
	if err != nil {
		log.Fatalf("HPO 存储初始化: %v", err)
	}

	// ---------- Deployment 对象（模型 × 副本 × 后端参数；与模型解耦）----------
	depStore, err := deployment.NewStore(st.DB)
	if err != nil {
		log.Fatalf("Deployment 存储初始化: %v", err)
	}
	depDocker := &deployment.DockerReplicaLauncher{Runner: launcher.LocalRunner{}}
	var depLauncher deployment.ReplicaLauncher = depDocker
	switch strings.ToLower(*depLauncherKind) {
	case "k8s", "kubernetes":
		depLauncher = &deployment.K8sReplicaLauncher{Runner: launcher.LocalRunner{}, Namespace: *k8sNamespace}
		log.Printf("Deployment 副本运行时：k8s（kubectl Pod，namespace=%s）", *k8sNamespace)
	default:
		log.Printf("Deployment 副本运行时：docker（DOCKER_HOST=ssh://<节点>）")
	}
	depCtrl := &deployment.Controller{
		Store:    depStore,
		Sched:    sch,
		Repo:     repo,
		Launcher: depLauncher,
		Prober:   deployment.DefaultProbe,
		SetRoute: func(route string, targets []deployment.RouteTarget) error {
			if gwHotRef.gw == nil {
				return nil // 网关未配置：不同步路由（部署对象仍可管理）
			}
			ts := make([]cloudgw.Target, 0, len(targets))
			for _, t := range targets {
				ts = append(ts, cloudgw.Target{Model: t.Model, Weight: t.Weight, URL: t.URL, Role: t.Role})
			}
			return gwHotRef.gw.SetRouteTargets(route, ts)
		},
		Logf: log.Printf,
	}
	evCfg := evals.Config{
		Endpoint:      *evalEndpoint,
		APIKey:        *evalAPIKey,
		JudgeEndpoint: *evalJudgeEndpoint,
		JudgeModel:    *evalJudgeModel,
		Concurrency:   4,
	}

	// F-D1-04 评测门禁 hook：发布单 gates.min_pass_rate>0 时步进前自动跑评测集
	// （数据集=PIME_RELEASE_EVAL_DATASET JSONL 路径；未配则 hook 返回错误=门禁失败，不盲推）
	// F-D1-04/F-D7-04 评测门禁：评测集清单（通用集 + 行业集，各带独立阈值）——
	// PIME_RELEASE_EVAL_DATASETS=<json>：[{"path":"medical-qa.jsonl","type":"medical","min_pass_rate":70},...]
	// 向后兼容：PIME_RELEASE_EVAL_DATASET 单路径 = 通用集（min_pass_rate 用 gates.MinPassRate）。
	// 任一集不达标 → 步进回滚（验收：医疗 LoRA 发布前行业集门禁生效）。
	evalSets := []evalSetSpec{}
	if multi := envOr("PIME_RELEASE_EVAL_DATASETS", ""); multi != "" {
		if err := json.Unmarshal([]byte(multi), &evalSets); err != nil {
			log.Fatalf("PIME_RELEASE_EVAL_DATASETS 解析: %v", err)
		}
	} else if single := envOr("PIME_RELEASE_EVAL_DATASET", ""); single != "" {
		evalSets = append(evalSets, evalSetSpec{Path: single, Type: "general"})
	}
	if len(evalSets) > 0 {
		releaseOrch.EvalHook = func(route, newModel string) (float64, error) {
			minOverall := 100.0
			for _, es := range evalSets {
				raw, err := os.ReadFile(es.Path)
				if err != nil {
					return 0, fmt.Errorf("评测集[%s]读取 %s: %w", es.Type, es.Path, err)
				}
				var ds evals.Dataset
				if err := json.Unmarshal(raw, &ds); err != nil {
					return 0, fmt.Errorf("评测集[%s]解析: %w", es.Type, err)
				}
				if len(ds.Cases) == 0 {
					return 0, fmt.Errorf("评测集[%s]为空", es.Type)
				}
				res, err := evalRunner.Run(context.Background(), 0, evalStore, evals.Config{
					Endpoint: evCfg.Endpoint, APIKey: evCfg.APIKey, Model: route,
					JudgeEndpoint: evCfg.JudgeEndpoint, JudgeModel: evCfg.JudgeModel,
					Concurrency: 2,
				}, ds)
				if err != nil {
					return 0, fmt.Errorf("评测集[%s]执行: %w", es.Type, err)
				}
				threshold := es.MinPassRate
				if threshold == 0 {
					threshold = 80 // 清单未带阈值用默认 80
				}
				log.Printf("[release-eval] route=%s model=%s set=%s(%s) pass_rate=%.1f%% threshold=%.1f%% judged=%d/%d",
					route, newModel, es.Path, es.Type, res.PassRate, threshold, res.Judged, res.Total)
				if res.PassRate < threshold {
					return 0, fmt.Errorf("评测集[%s] pass_rate %.1f%% < %.1f%%", es.Type, res.PassRate, threshold)
				}
				if res.PassRate < minOverall {
					minOverall = res.PassRate
				}
			}
			return minOverall, nil // 全部通过 → 返回最低集分数（保守口径进观察窗）
		}
		log.Printf("发布评测门禁已启用（F-D1-04/F-D7-04）：评测集 %d 个", len(evalSets))
	} // F-OB-03 评测-监控闭环（N2）：在线评测周期闭环（PIME_EVAL_LOOP_MODEL/HOURS/RATE 配置；
	// model 空=关闭）——线上采样回流 → LLM-as-Judge → pass_rate 进 monitor 时序
	started := startEvalLoop(evalLoopConfig{
		Model:      envOr("PIME_EVAL_LOOP_MODEL", ""),
		Hours:      envInt("PIME_EVAL_LOOP_HOURS", 6),
		Rate:       float64(envInt("PIME_EVAL_LOOP_RATE_PCT", 10)) / 100,
		Limit:      envInt("PIME_EVAL_LOOP_LIMIT", 50),
		MaskPrompt: envOr("PIME_EVAL_LOOP_MASK", "") != "",
	}, evalStore, evalRunner, evCfg, mon, log.Printf)
	if started {
		log.Printf("在线评测闭环已启动（F-OB-03）：pass_rate 进 monitor 时序")
	}

	// F-T-05 训练指标采集（N4）：60s ticker 扫描运行中 train 任务的 metrics 文件
	// → train.loss/<job> 等三序列 → 训练任务页曲线（60s 级刷新，PRD 验收）。
	// docker 形态：docker exec cat 容器内 JSONL（launcher 注入
	// PIME_TRAIN_METRICS_PATH=/workspace/train_metrics.jsonl）；
	// k8s 形态：kubectl exec 进 job Pod 采集（GPU 窗口联测收口，12-19）。
	jobMgr := jobs.NewManager(st.DB, q, jobLauncher)
	jobMgr.AssignNodes = func(n int, spec *jobs.Spec) []string {
		online, err := reg.List(nil)
		if err != nil {
			return nil
		}
		var hosts []string
		for _, nd := range online {
			if nd.Status == "online" && nd.Hostname != "" {
				hosts = append(hosts, nd.Hostname)
			}
		}
		if len(hosts) > n {
			hosts = hosts[:n]
		}
		return hosts
	}
	jobMgrDone := func(id string) error { return jobMgr.Complete(id, true) }
	// F-T-02 终态回写：k8s 形态探测 job succeeded≥completions → ReconcileDone 收敛
	// （Pod Completed 但 jobs 表 running 的缺口——GPU 窗口联测 12-19 发现）。
	// known=false（job 对象不存在，如被清理）跳过不误判。
	var jobDoneProbe jobs.JobDoneProbe
	if strings.EqualFold(*launcherKind, "k8s") {
		jobDoneProbe = func(jobID string) (bool, bool) {
			out, err := exec.Command("kubectl", "get", "job", "-n", *k8sNamespace, "pime-job-"+jobID,
				"-o", "jsonpath={.status.succeeded}:{.spec.completions}").Output()
			if err != nil || len(out) == 0 {
				return false, false // job 不存在/被清 → unknown
			}
			parts := strings.SplitN(string(out), ":", 2)
			succ, comp := 0, 1
			fmt.Sscanf(parts[0], "%d", &succ)
			if len(parts) > 1 {
				fmt.Sscanf(parts[1], "%d", &comp)
			}
			if comp <= 0 {
				comp = 1
			}
			return succ >= comp, true
		}
	}
	go func() { // 终态收敛 ticker（独立于指标采集，30s）
		tk2 := time.NewTicker(30 * time.Second)
		defer tk2.Stop()
		for range tk2.C {
			for _, id := range jobMgr.ReconcileDone(jobDoneProbe) {
				log.Printf("[jobs] %s 终态回写 done（k8s Job succeeded）", id)
			}
		}
	}()
	go func() {
		tk := time.NewTicker(60 * time.Second)
		defer tk.Stop()
		for range tk.C {
			rows, err := st.DB.Query(`SELECT id FROM jobs WHERE status='running' AND kind='train'`)
			if err != nil {
				continue
			}
			var ids []string
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			rows.Close()
			for _, id := range ids {
				var out []byte
				var err error
				if k8sExecCat != nil {
					// k8s 形态：kubectl exec 进 job Pod（容器 /workspace 由 launcher 写入）
					out, err = k8sExecCat(id)
				} else {
					// docker 形态：docker exec cat 容器内 JSONL
					out, err = exec.Command("docker", "exec", "pime-job-"+id, "cat", "/workspace/train_metrics.jsonl").Output()
				}
				if err == nil && len(out) > 0 {
					tmp := filepath.Join(os.TempDir(), "pime-train-metrics-"+id+".jsonl")
					if werr := os.WriteFile(tmp, out, 0644); werr == nil {
						n, err := jobs.CollectOnce(id, tmp, trainMetricsIngest{mon: mon})
						if err != nil {
							log.Printf("[train-metrics] %s 采集失败: %v", id, err)
						} else if n > 0 {
							log.Printf("[train-metrics] %s 采集 %d 样本", id, n)
						}
					}
				}
				// F-T-02 真机收口：k8s Job 终态探测（exec cat 对 Completed Pod 失败
				// → 状态永挂 running）——Succeeded 即回写 done（放行队列）。
				if k8sJobDone != nil {
					if ok, known := k8sJobDone(id); known && ok {
						if err := jobMgrDone(id); err == nil {
							log.Printf("[jobs] %s 完成（k8s Job Succeeded）→ done", id)
						}
					}
				}
			}
		}
	}()
	consoleH, err := buildConsole(st.DB, reg, q, repo, adminKeyList, cat, loraReg, jobLauncher, authProvider, *authMode, releaseOrch, gwHotRef, roleBindings, groupsFn, usersStore, evalStore, evalRunner, evCfg, billingStore, depCtrl, gwStore, orgUsageStore, jobMgr, hpoStore)
	if err != nil {
		log.Fatalf("控制台初始化: %v", err)
	}
	// N-5：请求级 trace 查询（GET /api/v1/trace?id=… 或 ?route=&model=&hours=）
	mux.HandleFunc("/api/v1/trace", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if traceStore == nil {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"enabled":false,"reason":"网关未配置（--gw-routes），trace 未启动"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if id := r.URL.Query().Get("id"); id != "" {
			sp, err := traceStore.Get(id)
			if err != nil {
				http.Error(w, "trace 不存在", 404)
				return
			}
			_ = json.NewEncoder(w).Encode(sp)
			return
		}
		hours := 1.0
		if hv := r.URL.Query().Get("hours"); hv != "" {
			fmt.Sscanf(hv, "%f", &hours)
		}
		route := r.URL.Query().Get("route")
		model := r.URL.Query().Get("model")
		if r.URL.Query().Get("summary") == "1" {
			sum, err := traceStore.Summary(route, time.Now().Add(-time.Duration(hours*float64(time.Hour))))
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			_ = json.NewEncoder(w).Encode(sum)
			return
		}
		limit := 100
		if lv := r.URL.Query().Get("limit"); lv != "" {
			fmt.Sscanf(lv, "%d", &limit)
		}
		items, err := traceStore.List(route, model, time.Now().Add(-time.Duration(hours*float64(time.Hour))), limit)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if items == nil {
			items = []trace.Span{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})

	// F-OB-01（N1）：gen_ai.* 语义 OTLP/JSON 导出——第三方（Grafana/Collector）按
	// semconv-genai 消费；与 /api/v1/trace 同参（route/model/hours/limit），format=otlp。
	mux.HandleFunc("/api/v1/trace/otlp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if traceStore == nil {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"enabled":false,"reason":"trace 未启动"}`))
			return
		}
		hours := 1.0
		if hv := r.URL.Query().Get("hours"); hv != "" {
			fmt.Sscanf(hv, "%f", &hours)
		}
		limit := 100
		if lv := r.URL.Query().Get("limit"); lv != "" {
			fmt.Sscanf(lv, "%d", &limit)
		}
		items, err := traceStore.List(r.URL.Query().Get("route"), r.URL.Query().Get("model"),
			time.Now().Add(-time.Duration(hours*float64(time.Hour))), limit)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		body, _, err := otelmap.Export(items)
		if err != nil {
			http.Error(w, "OTLP 导出失败: "+err.Error(), 500)
			return
		}
		_, _ = w.Write(body)
	})
	focusExporter := focus.New(st.DB)
	abuseChecker := abuse.New(st.DB)
	driftChecker := drift.New(st.DB)
	dsStore, err := datasets.NewStore(st.DB)
	if err != nil {
		log.Fatalf("数据集存储: %v", err)
	}
	abStore, err := abtest.NewStore(st.DB)
	if err != nil {
		log.Fatalf("A/B 实验存储: %v", err)
	}
	insightAnalyzer, err := insight.New(st.DB)
	if err != nil {
		log.Fatalf("业务分析存储: %v", err)
	}
	insightAnalyzer.CostOf = func(route string, prompt, cached, comp int64) float64 {
		if bs := billingStore; bs != nil {
			if c, err := bs.ChargeArgsCost(route, prompt, cached, comp); err == nil {
				return c
			}
		}
		return 0
	}

	// F-T-04 数据集管理端点（注册/列表/引用/产物）
	mux.HandleFunc("/api/v1/datasets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !consoleAdmin(w, r, adminKeyList) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			list, err := dsStore.List()
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if list == nil {
				list = []datasets.Dataset{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"datasets": list})
		case http.MethodPost:
			var body struct {
				Name    string `json:"name"`
				Version string `json:"version"`
				Source  string `json:"source"`
				Rows    int64  `json:"rows"`
				SizeMB  int64  `json:"size_mb"`
				Sha256  string `json:"sha256"`
				Tags    string `json:"tags"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				http.Error(w, "body 应为 {name, version, source, rows?, size_mb?, sha256?, tags?}", 400)
				return
			}
			d, err := dsStore.Register(body.Name, body.Version, body.Source, body.Rows, body.SizeMB, body.Sha256, body.Tags)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			_ = json.NewEncoder(w).Encode(d)
		default:
			http.Error(w, "仅支持 GET/POST", 405)
		}
	})
	mux.HandleFunc("/api/v1/datasets/artifacts", func(w http.ResponseWriter, r *http.Request) {
		if !consoleAdmin(w, r, adminKeyList) {
			return
		}
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Kind       string `json:"kind"`
				Name       string `json:"name"`
				JobID      string `json:"job_id"`
				DatasetRef string `json:"dataset_ref"`
				BaseModel  string `json:"base_model"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				http.Error(w, "body 应为 {kind(adapter/checkpoint), name, job_id, dataset_ref?, base_model?}", 400)
				return
			}
			a, err := dsStore.RegisterArtifact(body.Kind, body.Name, body.JobID, body.DatasetRef, body.BaseModel)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(a)
		case http.MethodGet:
			name := r.URL.Query().Get("name")
			ver := r.URL.Query().Get("version")
			if name == "" || ver == "" {
				http.Error(w, "name 与 version 必填", 400)
				return
			}
			arts, err := dsStore.ArtifactsOf(name, ver)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if arts == nil {
				arts = []datasets.Artifact{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"artifacts": arts})
		default:
			http.Error(w, "仅支持 GET/POST", 405)
		}
	})
	// F-OB-05 会话级视图（F-I-04 会话层级的数据消费面）：列表 + 单会话轮次明细
	// F-T-04 数据集血缘：jobs 提交后 dataset=<name@version> → AddRef（引用完整性）
	// （挂在 Submit 端点处的回调由 console deps 难以插入——用轮询兜底：job 落 running 时补记）
	go func() {
		seen := map[string]bool{}
		for {
			time.Sleep(30 * time.Second)
			rows, err := st.DB.Query(`SELECT id, yaml FROM jobs WHERE status IN ('running','queued') AND yaml LIKE '%dataset:%'`)
			if err != nil {
				continue
			}
			for rows.Next() {
				var id, yamlRaw string
				if rows.Scan(&id, &yamlRaw) != nil {
					continue
				}
				if seen[id] {
					continue
				}
				var sp struct {
					Dataset string `yaml:"dataset" json:"dataset"`
				}
				if json.Unmarshal([]byte(yamlRaw), &sp) == nil && strings.Contains(sp.Dataset, "@") {
					parts := strings.SplitN(sp.Dataset, "@", 2)
					if len(parts) == 2 {
						if err := dsStore.AddRef(parts[0], parts[1], id); err == nil {
							seen[id] = true
						}
					}
				}
			}
			rows.Close()
		}
	}()

	// F-B-05 A/B 实验（复用灰度层分配；报告三列）与 F-B-02 业务分析视图
	mux.HandleFunc("/api/v1/abtests", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !consoleAdmin(w, r, adminKeyList) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			list, err := abStore.List()
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if list == nil {
				list = []abtest.Experiment{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"experiments": list})
		case http.MethodPost:
			var body struct {
				Route   string `json:"route"`
				ArmA    string `json:"arm_a"`
				ArmB    string `json:"arm_b"`
				WeightB int    `json:"weight_b"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				http.Error(w, "body 应为 {route, arm_a, arm_b, weight_b}", 400)
				return
			}
			e, err := abStore.Create(body.Route, body.ArmA, body.ArmB, body.WeightB)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			// 建实验即设权重（B 臂=叠加层语义）
			if gwHotRef != nil && gwHotRef.gw != nil {
				if err := gwHotRef.gw.SetRouteWeights(body.Route, body.ArmB, body.WeightB, 0); err != nil {
					_ = abStore.Finish(e.ID, "aborted")
					http.Error(w, "设权重失败（实验已中止）: "+err.Error(), 400)
					return
				}
			}
			_ = json.NewEncoder(w).Encode(e)
		default:
			http.Error(w, "仅支持 GET/POST", 405)
		}
	})
	mux.HandleFunc("/api/v1/abtests/report", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !consoleAdmin(w, r, adminKeyList) {
			return
		}
		var body struct {
			ID         int64   `json:"id"`
			ArmAPass   float64 `json:"arm_a_pass_rate"` // -1=无
			ArmBPass   float64 `json:"arm_b_pass_rate"`
			MinSamples int     `json:"min_samples"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.ID <= 0 {
			http.Error(w, "body 应为 {id, arm_a_pass_rate?, arm_b_pass_rate?, min_samples?}", 400)
			return
		}
		e, err := abStore.Get(body.ID)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		if body.ArmAPass == 0 {
			body.ArmAPass = -1
		}
		if body.ArmBPass == 0 {
			body.ArmBPass = -1
		}
		started, _ := time.Parse(time.RFC3339, e.StartedAt)
		a, b, err := abStore.Collect(e, started, func(model string, prompt, cached, comp int64) float64 {
			c, _ := billingStore.ChargeArgsCost(model, prompt, cached, comp)
			return c
		})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		a.PassRate, b.PassRate = body.ArmAPass, body.ArmBPass
		rep := abtest.BuildReport(e, a, b, body.MinSamples, nil)
		_ = json.NewEncoder(w).Encode(rep)
	})
	mux.HandleFunc("/api/v1/abtests/finish", func(w http.ResponseWriter, r *http.Request) {
		if !consoleAdmin(w, r, adminKeyList) {
			return
		}
		var body struct {
			ID     int64  `json:"id"`
			Status string `json:"status"` // finished / aborted
			Reset  bool   `json:"reset"`  // 摘 B 臂权重回基线
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "body 应为 {id, status, reset?}", 400)
			return
		}
		e, err := abStore.Get(body.ID)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		if err := abStore.Finish(body.ID, body.Status); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if body.Reset && gwHotRef != nil && gwHotRef.gw != nil {
			_ = gwHotRef.gw.SetRouteWeights(e.Route, e.ArmB, 0, 0)
		}
		writeJSON(w, map[string]any{"ok": true, "id": body.ID, "status": body.Status, "weight_reset": body.Reset})
	})
	mux.HandleFunc("/api/v1/insight/topics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		hours := 24
		if hv := r.URL.Query().Get("hours"); hv != "" {
			fmt.Sscanf(hv, "%d", &hours)
		}
		topics, err := insightAnalyzer.Topics(hours)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if topics == nil {
			topics = []insight.Topic{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"topics": topics, "hours": hours})
	})
	mux.HandleFunc("/api/v1/insight/feedback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Route   string `json:"route"`
				Label   string `json:"label"`
				Comment string `json:"comment"`
				KeyID   string `json:"key_id"`
				TraceID string `json:"trace_id"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Route == "" {
				http.Error(w, "body 应为 {route, label(up/down/flag), comment?, key_id?, trace_id?}", 400)
				return
			}
			f, err := insightAnalyzer.AddFeedback(body.Route, body.Label, body.Comment, body.KeyID, body.TraceID)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			_ = json.NewEncoder(w).Encode(f)
		case http.MethodGet:
			fl, err := insightAnalyzer.ListFeedback(100)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if fl == nil {
				fl = []insight.Feedback{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"feedback": fl})
		default:
			http.Error(w, "仅支持 GET/POST", 405)
		}
	})
	mux.HandleFunc("/api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if traceStore == nil {
			_, _ = w.Write([]byte(`{"enabled":false,"reason":"trace 未启动"}`))
			return
		}
		if id := strings.TrimPrefix(r.URL.Path, "/api/v1/sessions/"); id != "" && id != "/api/v1/sessions" {
			turns, err := traceStore.SessionTurns(id, 200)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if turns == nil {
				turns = []trace.Span{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": id, "turns": turns})
			return
		}
		limit := 50
		if lv := r.URL.Query().Get("limit"); lv != "" {
			fmt.Sscanf(lv, "%d", &limit)
		}
		sessions, err := traceStore.ListSessions(limit)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if sessions == nil {
			sessions = []trace.SessionSummary{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": sessions})
	})
	mux.Handle("/", consoleH)

	// 失联扫描（每 15s 一次；60s 失联阈值由 Registry 控制）
	go func() {
		for {
			time.Sleep(15 * time.Second)
			if lost, err := reg.Sweep(); err == nil && len(lost) > 0 {
				log.Printf("节点失联标记 unavailable: %v", lost)
			}
		}
	}()

	// ---------- C04/C05：统一推理网关 ----------
	// 网关只要配了 gw-keys 就启动：路由可为空（静态 gw-routes 可选；Deployment 的 running 副本经
	// SetRouteTargets 动态挂路由，路由名 = Deployment 名）。
	if *gwKeys != "" {
		routes := map[string][]cloudgw.Target{}
		if strings.TrimSpace(*gwRoutes) != "" {
			if err := json.Unmarshal([]byte(*gwRoutes), &routes); err != nil {
				log.Fatalf("gw-routes 解析: %v", err)
			}
		}
		var keys []cloudgw.KeyConfig
		if err := json.Unmarshal([]byte(*gwKeys), &keys); err != nil {
			log.Fatalf("gw-keys 解析: %v", err)
		}
		// 网关 Key / Adapter 持久化：flags 作种子覆盖写入 → 全量从表加载（控制台增删改重启后保留）
		if err := gwStore.seed(keys, parseAdapters(*gwAdapters)); err != nil {
			log.Fatalf("网关配置种子写入: %v", err)
		}
		dbKeys, err := gwStore.loadKeys()
		if err != nil {
			log.Fatalf("网关 Key 加载: %v", err)
		}
		dbAdapters, err := gwStore.loadAdapters()
		if err != nil {
			log.Fatalf("网关 Adapter 加载: %v", err)
		}
		gw, err := cloudgw.New(&cloudgw.Config{Keys: dbKeys, Routes: routes, Adapters: dbAdapters}, &usageMeter{db: st.DB})
		if err != nil {
			log.Fatalf("网关初始化: %v", err)
		}
		// 月度 token 限额闸门（任一 key 配了 monthly_token_quota 才有意义；统一挂上，quota=0 的 key 不检查）
		gw.WithMonthlyQuota(&usageMeter{db: st.DB})
		// 计费：finish 按 usage×价格扣 Key 额度 + 请求前超额闸门
		gw.WithBilling(billingAdapt)
		// 组织月度预算硬闸门（orgusage.IsOrgExceeded 桥接——orgUsageStore 已在上方装配）
		billingAdapt.OrgExceededFn = orgUsageStore.IsOrgExceeded
		gwHotRef.gw = gw
		// N-5 请求级 LLM trace：traceStore 挂网关（查询端点已在控制面装配）
		ts, err := trace.NewStore(st.DB, *traceSample)
		if err != nil {
			log.Fatalf("trace 存储初始化: %v", err)
		}
		traceStore = ts
		gw.WithTracer(traceStore)
		// D1 引擎侧 trace：OTLP 接收端点（引擎经 OTEL env 上报，按 trace_id 关联网关 span）
		engIngest, err := engineadapter.NewIngest(st.DB)
		if err != nil {
			log.Fatalf("引擎 trace 初始化: %v", err)
		}
		mux.Handle("/api/v1/engine/otlp", engIngest.Handler())
		// 方案 A：明文 HTTP OTLP 端口（引擎容器不信任自签 CA；仅内网）
		if *engineOTLPHTTP != "" {
			muxOTLP := http.NewServeMux()
			muxOTLP.Handle("/api/v1/engine/otlp", engIngest.Handler())
			go func() {
				log.Printf("引擎 OTLP HTTP 接收: http://0.0.0.0%s/api/v1/engine/otlp", *engineOTLPHTTP)
				if err := http.ListenAndServe(*engineOTLPHTTP, muxOTLP); err != nil {
					log.Printf("OTLP HTTP 端口退出: %v", err)
				}
			}()
		}
		mux.HandleFunc("/api/v1/engine/trace", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("summary") == "1" {
				sums, err := engIngest.Summary(r.URL.Query().Get("route"))
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				_ = json.NewEncoder(w).Encode(sums)
				return
			}
			spans, err := engIngest.List(r.URL.Query().Get("route"), r.URL.Query().Get("model"), 200)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			_ = json.NewEncoder(w).Encode(spans)
		})
		otelEndpoint = *ctrlAddr // 控制面地址即 OTLP 接收端点（同进程；生产部署经内网可达地址）
		go func() {
			tk := time.NewTicker(time.Hour)
			defer tk.Stop()
			for range tk.C {
				if n, err := traceStore.Retention(time.Duration(*traceRetentionH) * time.Hour); err != nil {
					log.Printf("trace 清理失败: %v", err)
				} else if n > 0 {
					log.Printf("trace 清理 %d 条", n)
				}
				_ = traceStore.Flush()
			}
		}()
		_ = router.New(nil) // C05 路由器已就绪；实例指标接入后启用
		go func() {
			if tlsCfg != nil {
				log.Printf("统一推理网关: https://%s", *gwAddr)
				if err := http.ListenAndServeTLS(*gwAddr, pkiBundle.Cert, pkiBundle.Key, gw); err != nil {
					log.Printf("网关退出: %v", err)
				}
				return
			}
			log.Printf("统一推理网关: %s", *gwAddr)
			if err := http.ListenAndServe(*gwAddr, gw); err != nil {
				log.Printf("网关退出: %v", err)
			}
		}()
	}

	// C06 自动扩缩：每 10s 评估带策略的 Deployment（P99=近 60s 网关 TTFT P99；Running=近 60s 样本数）
	autoscaleScaler := autoscaler.New(func(model string, replicas int) error { return depCtrl.Scale(model, replicas) })
	go func() {
		tk := time.NewTicker(10 * time.Second)
		defer tk.Stop()
		for range tk.C {
			autoscaleOnce(depCtrl, autoscaleScaler, engineSignalProvider(depCtrl, traceStore, time.Now()), log.Printf)
		}
	}()

	// F-B-04 异常用量检测（N2）：每小时一轮（Key 突增/错误率突增/深夜高频），
	// 发现接 notify（--notify-config 配置时；60s 去重由 Notifier 自带）。
	// F-B-03 预算告警同轮：项目月度成本 ≥ budget_usd → 告警（同账期一次）。
	if err := focus.EnsureBudgetSchema(st.DB); err != nil {
		log.Printf("预算 schema: %v", err)
	}
	if off := envInt("PIME_ABUSE_OFFHOURS_START", -1); off >= 0 {
		abuseChecker.OffHoursStart = off
		abuseChecker.OffHoursEnd = envInt("PIME_ABUSE_OFFHOURS_END", 6)
	}
	go func() {
		tk := time.NewTicker(time.Hour)
		defer tk.Stop()
		for range tk.C {
			findings, err := abuseChecker.Check()
			if err != nil {
				log.Printf("[abuse] 检测失败: %v", err)
				continue
			}
			for _, f := range findings {
				log.Printf("[abuse] %s: %s", f.Kind, f.Detail)
				if notifier != nil {
					na := notify.Alert{
						TS: time.Now().UTC().Format(time.RFC3339), Rule: "abuse-" + f.Kind,
						Series: f.Subject, Value: f.Value, Severity: "warning", Message: f.Detail,
					}
					go func(na notify.Alert) { _ = notifier.Notify(context.Background(), na) }(na)
				}
			}
			// F-OB-04 质量漂移（错误率/延迟/输出坍缩）
			dfindings, err := driftChecker.Check()
			if err != nil {
				log.Printf("[drift] 检测失败: %v", err)
			}
			for _, f := range dfindings {
				log.Printf("[drift] %s: %s", f.Kind, f.Detail)
				if notifier != nil {
					na := notify.Alert{
						TS: time.Now().UTC().Format(time.RFC3339), Rule: "drift-" + f.Kind,
						Series: f.Model, Value: f.Value, Severity: "warning", Message: f.Detail,
					}
					go func(na notify.Alert) { _ = notifier.Notify(context.Background(), na) }(na)
				}
			}
			// 预算触顶（F-B-03）
			alerts, err := focusExporter.CheckBudgets()
			if err != nil {
				log.Printf("[budget] 检测失败: %v", err)
				return
			}
			for _, b := range alerts {
				msg := fmt.Sprintf("项目 %s 月度成本 %.2f USD 已达预算 %.2f USD（%.0f%%）",
					b.Project, b.SpentUSD, b.BudgetUSD, b.UsedPct)
				log.Printf("[budget] %s", msg)
				if notifier != nil {
					na := notify.Alert{
						TS: time.Now().UTC().Format(time.RFC3339), Rule: "budget-exceeded",
						Series: b.Project, Value: b.SpentUSD, Threshold: b.BudgetUSD,
						Severity: "critical", Message: msg,
					}
					go func(na notify.Alert) { _ = notifier.Notify(context.Background(), na) }(na)
				}
			}
		}
	}()

	// F-B-03 FOCUS 1.3 成本报导出（CSV；财务侧 chargeback/showback）
	mux.HandleFunc("/api/v1/focus/export", func(w http.ResponseWriter, r *http.Request) {
		month := r.URL.Query().Get("month")
		csv, _, err := focusExporter.CSV(month)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=prime-focus-%s.csv",
			map[bool]string{true: month, false: time.Now().UTC().Format("2006-01")}[month != ""]))
		_, _ = w.Write(csv)
	})

	// Deployment 控制器：引擎 OTLP 端点 + 周期收敛（5s；幂等，无部署时为空转）
	depDocker.OTELEndpoint = otelEndpoint
	go func() {
		for {
			time.Sleep(5 * time.Second)
			if err := depCtrl.Reconcile(); err != nil {
				log.Printf("[deployment] reconcile: %v", err)
			}
		}
	}()

	if tlsCfg != nil {
		log.Printf("控制面: https://%s（TLS 已启用；院端信任 CA: GET /api/v1/pki/ca.crt）", *ctrlAddr)
		if err := http.ListenAndServeTLS(*ctrlAddr, pkiBundle.Cert, pkiBundle.Key, mux); err != nil {
			log.Fatal(err)
		}
	} else {
		log.Printf("控制面: %s（C01 心跳 /api/agent、C13 控制台 /、E03 用量接收）", *ctrlAddr)
		if err := http.ListenAndServe(*ctrlAddr, mux); err != nil {
			log.Fatal(err)
		}
	}
}

// parseAdapters 解析网关 LoRA 回注配置（空串返回 nil）。
func parseAdapters(raw string) map[string]string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		log.Fatalf("gw-adapters 解析: %v", err)
	}
	return m
}

func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func buildConsole(db *sql.DB, reg *node.Registry, q *queue.Queue, repo *modelctl.Repo, keys []string, cat *catalog.Catalog, loraReg *lora.Registry, launch jobs.Launcher, authProvider func(user, secret string) (string, string, error), authMode string, relOrch *release.Orchestrator, gwHotRef *struct{ gw *cloudgw.Gateway }, roleBindings *rbac.RoleBindings, groupsFn func(subject string) []string, us *users.Store, evStore *evals.Store, evRunner *evals.Runner, evalCfg evals.Config, bs *billing.Store, depCtrl *deployment.Controller, gwAdmin *gwAdminStore, orgUsageStore *orgusage.Store, jobMgr *jobs.Manager, hpoStore *hpo.Store) (http.Handler, error) {
	mgr := jobMgr // F-T-02：与 main ticker 共享同一 Manager（终态回写 ReconcileDone 语义）
	// 真实节点分配：从在线节点取 Hostname（DockerLauncher 经 DOCKER_HOST=ssh://<host> 远程拉起）
	mgr.AssignNodes = func(n int, spec *jobs.Spec) []string {
		online, err := reg.List(nil)
		if err != nil {
			return nil
		}
		var hosts []string
		for _, nd := range online {
			if nd.Status == "online" && nd.Hostname != "" {
				hosts = append(hosts, nd.Hostname)
			}
		}
		if len(hosts) > n {
			hosts = hosts[:n]
		}
		return hosts
	}
	c, err := console.New(db, console.Deps{
		Keys:              keys,
		AuthProvider:      authProvider,
		RoleBindings:      roleBindings,
		GroupsFromSubject: groupsFn,
		ListUsers:         func() (any, error) { return us.List() },
		CreateUser: func(raw []byte) (any, error) {
			var body struct {
				users.User
				Password string `json:"password"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				return nil, err
			}
			if err := us.CreateUser(body.User, body.Password); err != nil {
				return nil, err
			}
			return us.Get(body.User.Username)
		},
		SetUserRole:     us.SetRole,
		SetUserDisabled: us.SetDisabled,
		DeleteUser:      us.Delete,
		SetUserPassword: us.SetPassword,
		UserAuth:        us.Authenticate,
		ListOrgs:        func() (any, error) { return us.ListOrgs() },
		CreateOrg: func(raw []byte) (any, error) {
			var o users.Org
			if err := json.Unmarshal(raw, &o); err != nil {
				return nil, err
			}
			if err := us.CreateOrg(o); err != nil {
				return nil, err
			}
			return o, nil
		},
		UpdateOrg: us.UpdateOrg,
		DeleteOrg: us.DeleteOrg,
		CreateEval: func(model string, dataset json.RawMessage) (any, error) {
			var cases []evals.Case
			if err := json.Unmarshal(dataset, &cases); err != nil {
				return nil, fmt.Errorf("dataset 应为 [{prompt,expected}] 数组: %w", err)
			}
			ds := evals.Dataset{Cases: cases}
			id, err := evStore.Create(model, ds)
			if err != nil {
				return nil, err
			}
			return map[string]any{"id": id, "total": len(ds.Cases), "status": "pending"}, nil
		},
		RunEval: func(id int64) (any, error) {
			r, err := evStore.Get(id)
			if err != nil {
				return nil, err
			}
			var dsRaw string
			if err := evStore.DB.QueryRow(`SELECT dataset FROM evals WHERE id=?`, id).Scan(&dsRaw); err != nil {
				return nil, err
			}
			var ds evals.Dataset
			_ = json.Unmarshal([]byte(dsRaw), &ds)
			go func() {
				if _, err := evRunner.Run(context.Background(), id, evStore, evals.Config{
					Endpoint: evalCfg.Endpoint, APIKey: evalCfg.APIKey, Model: r.Model,
					JudgeEndpoint: evalCfg.JudgeEndpoint, JudgeModel: evalCfg.JudgeModel,
					Concurrency: 4,
				}, ds); err != nil {
					log.Printf("评测 %d 失败: %v", id, err)
					_ = evStore.SetStatus(id, evals.StatusFailed)
				}
			}()
			return map[string]any{"id": id, "status": "running"}, nil
		},
		GetEval:    func(id int64) (any, error) { return evStore.Get(id) },
		ListEvals:  func() (any, error) { return evStore.List() },
		ListPrices: func() (any, error) { return bs.ListPrices() },
		SetPrice: func(raw []byte) (any, error) {
			var p billing.ModelPrice
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			if err := bs.SetPrice(p); err != nil {
				return nil, err
			}
			return p, nil
		},
		DeletePrice:  bs.DeletePrice,
		ListKeyQuota: func() (any, error) { return bs.ListKeyQuotas() },
		SetKeyQuota:  bs.SetQuota,
		AddKeyQuota: func(name string, deltaMu int64) (any, error) {
			remain, err := bs.AddQuota(name, deltaMu)
			if err != nil {
				return nil, err
			}
			return map[string]any{"name": name, "remain_mu": remain}, nil
		},
		AuthMode:    authMode,
		ListCatalog: func(query string) (any, error) { return cat.Search(query), nil },
		CatalogPrefill: func(name, version string) (any, error) {
			e, ok := cat.Lookup(name)
			if !ok {
				return nil, fmt.Errorf("目录中不存在模型 %s", name)
			}
			return e.Prefill(version), nil
		},
		ListLora:    func(baseModel string) (any, error) { return loraReg.List(baseModel) },
		ListEngines: func() (any, error) { return engines.Default().List(), nil },
		SetRouteWeights: func(route, newModel string, newWeight, oldWeight int) error {
			if gwHotRef == nil || gwHotRef.gw == nil {
				return fmt.Errorf("网关未配置，无法热更权重")
			}
			return gwHotRef.gw.SetRouteWeights(route, newModel, newWeight, oldWeight)
		},
		GetRouteWeights: func(route string) (any, error) {
			if gwHotRef == nil || gwHotRef.gw == nil {
				return nil, fmt.Errorf("网关未配置")
			}
			return gwHotRef.gw.RouteWeightsSnapshot(route)
		},
		// Deployment 自动扩缩策略（C06）
		GetDeploymentAutoscale: func(name string) (any, error) {
			p, err := depCtrl.Store.GetAutoscale(name)
			if err != nil {
				return nil, err
			}
			if p == nil {
				return deployment.AutoscalePolicy{Deployment: name, Enabled: false, MinReplicas: 1, MaxReplicas: 4, ScaleDownAfterS: 600, CooldownS: 600}, nil
			}
			return p, nil
		},
		SetDeploymentAutoscale: func(name string, raw []byte) (any, error) {
			var p deployment.AutoscalePolicy
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			p.Deployment = name
			if _, err := depCtrl.Store.Get(name); err != nil {
				return nil, err // 部署必须存在
			}
			if err := depCtrl.Store.SetAutoscale(p); err != nil {
				return nil, err
			}
			return depCtrl.Store.GetAutoscale(name)
		},
		DeleteDeploymentAutoscale: func(name string) error { return depCtrl.Store.DeleteAutoscale(name) },
		// 用量成本 / 卡时统计
		UsageCost: func(hours int) (any, error) { return usageCostRows(db, bs, hours) },
		GPUHours:  func(hours int) (any, error) { return depCtrl.GPUHours(hours) },
		// 网关 API Key / LoRA 适配器（运行期管理，控制台「网关」视图）
		ListGwKeys:      func() (any, error) { return gwAdmin.ListKeys() },
		UpsertGwKey:     func(raw []byte) (any, error) { return gwAdmin.UpsertKey(raw) },
		DeleteGwKey:     func(k string) error { return gwAdmin.DeleteKey(k) },
		ListGwAdapters:  func() (any, error) { return gwAdmin.ListAdapters() },
		UpsertGwAdapter: func(raw []byte) (any, error) { return gwAdmin.UpsertAdapter(raw) },
		DeleteGwAdapter: func(a string) error { return gwAdmin.DeleteAdapter(a) },
		// Deployment 对象：创建/扩缩/重启后异步收敛（不阻塞 HTTP；5s 周期 Reconcile 兜底）
		ListDeployments: func() (any, error) { return depCtrl.Store.List() },
		CreateDeployment: func(raw []byte) (any, error) {
			var sp deployment.Spec
			if err := json.Unmarshal(raw, &sp); err != nil {
				return nil, err
			}
			d, err := depCtrl.Store.Create(sp)
			if err != nil {
				return nil, err
			}
			go func() { _ = depCtrl.Reconcile() }()
			return depCtrl.Store.Get(d.Spec.Name)
		},
		ApplyManifest: func(raw []byte) (any, error) {
			// F-D1-02：清单 → 编排计划 → 执行（modelctl/deployment 经 deps 语义对齐）
			mf, err := manifest.Parse(raw)
			if err != nil {
				return nil, err
			}
			ex := manifest.Executor{
				ModelExists: func(name, version string) (bool, error) {
					_, err := repo.Get(name, version)
					return err == nil, nil
				},
				ImportModel: func(mraw []byte) error {
					meta := modelctl.Metadata{}
					if err := json.Unmarshal(mraw, &meta); err != nil {
						return err
					}
					if mf.Model.VerifyKey != "" {
						// F-D1-01 联动：清单声明验签公钥 → 该模型导入强制验签
						// （buildConsole 无 modelPool flag——从 repo.PoolDir 取，同一池路径）
						r := modelctl.NewRepo(db, repo.PoolDir)
						r.VerifyPubKey = mf.Model.VerifyKey
						_, err := r.Import(meta)
						if err != nil && strings.Contains(err.Error(), "已存在") {
							return nil
						}
						return err
					}
					if _, err := repo.Import(meta); err != nil && strings.Contains(err.Error(), "已存在") {
						return nil
					}
					return err
				},
				CreateDeployment: func(draw []byte) error {
					var sp deployment.Spec
					if err := json.Unmarshal(draw, &sp); err != nil {
						return err
					}
					d, err := depCtrl.Store.Create(sp)
					if err != nil {
						return err
					}
					go func() { _ = depCtrl.Reconcile() }()
					_, err = depCtrl.Store.Get(d.Spec.Name)
					return err
				},
				SetAutoscale: func(name string, araw []byte) error {
					pol, err := deployment.ParseAutoscalePolicy(araw)
					if err != nil {
						return err
					}
					pol.Deployment = name
					return depCtrl.Store.SetAutoscale(pol)
				},
			}
			plan, err := mf.Apply(ex)
			if err != nil {
				return map[string]any{"ok": false, "plan": planSteps(plan), "error": err.Error()}, err
			}
			return map[string]any{"ok": true, "plan": planSteps(plan), "audit": plan.AuditMsg}, nil
		},
		DeleteDeployment: func(name string) error { return depCtrl.DeleteDeployment(name) },
		ScaleDeployment: func(name string, replicas int) (any, error) {
			d, err := depCtrl.Store.Get(name)
			if err != nil {
				return nil, err
			}
			d.Spec.Replicas = replicas
			if err := depCtrl.Store.SetSpec(d.Spec); err != nil {
				return nil, err
			}
			go func() { _ = depCtrl.Reconcile() }()
			return depCtrl.Store.Get(name)
		},
		RestartDeployment: func(name string) (any, error) { return depCtrl.RestartDeployment(name) },
		// orgusage：组织成员/组/用量聚合（参考 GPUStack 官方 model_usages + usage 查询语义）
		ListOrgMembers: func(org string) (any, error) { return orgUsageStore.ListOrgMembers(org) },
		AddOrgMember: func(org string, raw []byte) (any, error) {
			var body struct{ Username, Role string }
			if err := json.Unmarshal(raw, &body); err != nil || body.Username == "" {
				return nil, fmt.Errorf("body 应为 {username, role?}")
			}
			if err := orgUsageStore.AddOrgMember(org, body.Username, body.Role); err != nil {
				return nil, err
			}
			return orgUsageStore.ListOrgMembers(org)
		},
		RemoveOrgMember: func(org, username string) error { return orgUsageStore.RemoveOrgMember(org, username) },
		ListGroups:      func(org string) (any, error) { return orgUsageStore.ListGroups(org) },
		AddGroup: func(raw []byte) (any, error) {
			var body struct{ Name, Org, Description string }
			if err := json.Unmarshal(raw, &body); err != nil || body.Name == "" {
				return nil, fmt.Errorf("body 应为 {name, org?, description?}")
			}
			if err := orgUsageStore.AddGroup(body.Name, body.Org, body.Description); err != nil {
				return nil, err
			}
			return orgUsageStore.ListGroups(body.Org)
		},
		DeleteGroup: func(name string) error { return orgUsageStore.DeleteGroup(name) },
		UsageReport: func(query string) (any, error) {
			qv, err := url.ParseQuery(query)
			if err != nil {
				return nil, err
			}
			return orgUsageStore.Query(orgusage.QueryParams{
				From:    qv.Get("from"),
				To:      qv.Get("to"),
				Org:     qv.Get("org"),
				User:    qv.Get("user"),
				Key:     qv.Get("key"),
				GroupBy: qv.Get("group_by"),
				Scope:   qv.Get("scope"),
				Limit:   atoiDefault(qv.Get("limit"), 200),
			})
		},
		UsageRebuild: func() (any, error) {
			n, err := orgUsageStore.Rebuild()
			if err != nil {
				return nil, err
			}
			return map[string]any{"rebuilt_rows": n}, nil
		},
		// 组织计费：预算与账单（内部额度=计费的组织维度）
		SetOrgBudget: func(org string, usd float64) error { return orgUsageStore.SetOrgBudget(org, usd) },
		OrgInvoice:   func(org, month string) (any, error) { return orgUsageStore.OrgInvoiceLines(org, month) },
		OrgBudgetStatus: func(org string) (any, error) {
			used, err := orgUsageStore.OrgMonthUsed(org, "")
			if err != nil {
				return nil, err
			}
			exceeded, _ := orgUsageStore.IsOrgExceeded(org)
			var budget float64
			_ = orgUsageStore.DB.QueryRow(`SELECT COALESCE(budget_usd,0) FROM orgs WHERE name=?`, org).Scan(&budget)
			return map[string]any{"org": org, "budget_usd": budget, "month_used_usd": used, "exceeded": exceeded, "month": time.Now().UTC().Format("2006-01")}, nil
		},
		// HPO sweep（F-H-01：网格展开 → trial 子任务走 train 面提交 → UpdateTrial 回填）
		CreateSweep: func(raw []byte) (any, error) {
			var spec hpo.SweepSpecYAML
			if err := json.Unmarshal(raw, &spec); err != nil {
				return nil, fmt.Errorf("sweep spec 解析失败: %w", err)
			}
			return hpoStore.Create(spec)
		},
		ListSweeps: func() (any, error) { return hpoStore.List() },
		RunSweep: func(id int64) (any, error) {
			sw, err := hpoStore.Get(id)
			if err != nil {
				return nil, err
			}
			submitted := []map[string]any{}
			for _, tj := range sw.TrialJobs() {
				yb, _ := json.Marshal(tj.JobYAML)
				jid, pos, serr := jobMgr.Submit(yb)
				if serr != nil {
					return nil, fmt.Errorf("trial %d 提交失败: %w", tj.Trial.Index, serr)
				}
				_ = hpoStore.UpdateTrial(id, tj.Trial.Index, hpo.TrialSpec{Index: tj.Trial.Index, Params: tj.Trial.Params, JobID: jid, Status: "queued"})
				row := map[string]any{"index": tj.Trial.Index, "job_id": jid}
				if pos != nil {
					row["queue_position"] = pos.Index
				}
				submitted = append(submitted, row)
			}
			return map[string]any{"sweep_id": id, "trials_submitted": submitted}, nil
		},
		SweepReport: func(id int64) (any, error) {
			sw, err := hpoStore.Get(id)
			if err != nil {
				return nil, err
			}
			return hpo.BuildReport(sw), nil
		},
		UpdateSweepTrial: func(id int64, index int, raw []byte) (any, error) {
			var body struct {
				Index    int               `json:"index"`
				Params   map[string]string `json:"params,omitempty"`
				Status   string            `json:"status,omitempty"`
				JobID    string            `json:"job_id,omitempty"`
				PassRate *float64          `json:"pass_rate,omitempty"` // 指针=未传不动（避免覆盖 -1 未评测哨兵）
				AvgScore *float64          `json:"avg_score,omitempty"`
				Result   string            `json:"result_json,omitempty"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				return nil, err
			}
			idx := body.Index
			if index >= 0 {
				idx = index
			}
			tr := hpo.TrialSpec{Index: idx, Params: body.Params, Status: body.Status, JobID: body.JobID, PassRate: -1}
			if body.PassRate != nil {
				tr.PassRate = *body.PassRate
			}
			if body.AvgScore != nil {
				tr.AvgScore = *body.AvgScore
			}
			tr.ResultJSON = body.Result
			if err := hpoStore.UpdateTrial(id, idx, tr); err != nil {
				return nil, err
			}
			sw, _ := hpoStore.Get(id)
			return hpo.BuildReport(sw), nil
		},
		// F-D1-05 零停机滚动升级
		RollingStart: func(name, newVersion string) (any, error) {
			if err := depCtrl.RollingStart(name, newVersion); err != nil {
				return nil, err
			}
			go func() { // 滚动推进循环：Step→Reconcile 交替直到 done（失败率门禁由 drift 规则兜底）
				for i := 0; i < 200; i++ {
					done, err := depCtrl.RollingStep(name)
					if err != nil {
						log.Printf("滚动 %s 步进失败: %v", name, err)
						_ = depCtrl.AbortRolling(name)
						return
					}
					_ = depCtrl.Reconcile()
					if done {
						return
					}
					time.Sleep(5 * time.Second)
				}
				log.Printf("滚动 %s 超时未完成，中止", name)
				_ = depCtrl.AbortRolling(name)
			}()
			return depCtrl.Store.Get(name)
		},
		RollingStatus: func(name string) (any, error) {
			return depCtrl.Store.Get(name)
		},
		RollingAbort: func(name string) (any, error) {
			if err := depCtrl.AbortRolling(name); err != nil {
				return nil, err
			}
			return depCtrl.Store.Get(name)
		},
		// F-D1-03 变体路由
		RegisterVariant: func(body string) (any, error) {
			var req struct {
				Base    string `json:"base"`
				Version string `json:"version"`
				Variant string `json:"variant"`
			}
			if err := json.Unmarshal([]byte(body), &req); err != nil {
				return nil, fmt.Errorf("body 应为 {base, version, variant}: %w", err)
			}
			if req.Base == "" || req.Version == "" || req.Variant == "" {
				return nil, fmt.Errorf("base/version/variant 均必填")
			}
			return repo.RegisterVariant(req.Base, req.Version, req.Variant)
		},
		ListVariants: func(name string) (any, error) {
			// 主版本 = 该模型最新 ready 非变体版本
			bv, err := repo.BaseVersion(name)
			if err != nil {
				return nil, err
			}
			return repo.ListVariants(name, bv)
		},
		// C08 发布单：Run 前台阻塞（每步观察窗），HTTP 侧异步起 goroutine 返回 running
		CreateRelease: func(route, newModel string, steps []release.Step, gates release.GateCfg) (any, error) {
			return relOrch.Create(route, newModel, steps, gates)
		},
		RunRelease: func(id int64) (any, error) {
			if _, err := relOrch.Get(id); err != nil {
				return nil, err
			}
			go func() {
				if _, err := relOrch.Run(id); err != nil {
					log.Printf("发布 %d 失败: %v", id, err)
				}
			}()
			return map[string]any{"id": id, "status": "running"}, nil
		},
		ListReleases: func() (any, error) { return relOrch.List() },
		GetRelease:   func(id int64) (any, error) { return relOrch.Get(id) },
		AbortRelease: func(id int64) (any, error) { return relOrch.Abort(id) },
		ListQuota:    func() (any, error) { return q.ListQuotas() },
		SetQuota: func(project string, maxGpus, maxJobs int) error {
			return q.SetQuota(queue.Quota{Project: project, MaxGPUs: maxGpus, MaxJobs: maxJobs})
		},
		RegisterLora: func(raw []byte) (any, error) {
			var a lora.Adapter
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, err
			}
			return loraReg.Register(a)
		},
		DeleteLora: func(name, version string) error { return loraReg.Delete(name, version) },
		ListNodes:  func(labels map[string]string) (any, error) { return reg.List(labels) },
		SetLabels:  func(id string, labels map[string]string) error { return reg.SetLabels(id, labels) },
		ListModels: func() (any, error) { return repo.List() },
		ImportModel: func(raw []byte) (any, error) {
			var m modelctl.Metadata
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, err
			}
			return repo.Import(m)
		},
		DeleteModel: func(name, version string) error { return repo.Delete(name, version) },
		ListJobs:    func() (any, error) { return jobList(db) },
		SubmitJob: func(raw []byte) (any, error) {
			id, pos, err := mgr.Submit(raw)
			if err != nil {
				return nil, err
			}
			out := map[string]any{"id": id}
			if pos != nil {
				out["queued"] = true
				out["position"] = pos
			}
			return out, nil
		},
		GetJob: func(id string) (any, error) { return mgr.Get(id) },
		JobLogs: func(id, token string, tail int) (string, error) {
			// F-T-03：环境日志默认 token 鉴权（授权失败 403；不泄漏任务存在性差异）
			if err := mgr.Authorize(id, token); err != nil {
				return "", err
			}
			return mgr.Logs(id, tail)
		},
		UsageByProject: func(project string) (any, error) { return q.ProjectUsage(project) },
		UsageByKey:     func(key string) (any, error) { return usageByKey(db, key) },
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// ---------- 用量计量写入（C04 meter 接口）----------

type usageMeter struct{ db *sql.DB }

func (u *usageMeter) Record(ts, route, model, keyID, project string, prompt, completion, cached, requests int64, errCode string) {
	_, _ = u.db.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests, error_code)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, ts, route, model, keyID, project, prompt, completion, cached, requests, errCode)
}

// MonthTokens 实现MonthlyQuota：该 key 自本月 1 日 0 点（UTC）起的 prompt+completion 累计。
// ts 是 RFC3339 文本，前缀比较（本月起始字符串 <= ts）即月份过滤。
func (u *usageMeter) MonthTokens(keyID string) (int64, error) {
	monthStart := time.Now().UTC().Format("2006-01") + "-01T00:00:00Z"
	var sum int64
	err := u.db.QueryRow(`SELECT COALESCE(SUM(prompt_tokens+completion_tokens),0) FROM usage
		WHERE api_key_id=? AND ts>=?`, keyID, monthStart).Scan(&sum)
	return sum, err
}

func usageByKey(db *sql.DB, key string) (any, error) {
	rows, err := db.Query(`SELECT COALESCE(SUM(requests),0), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0)
		FROM usage WHERE api_key_id=?`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reqs, prompt, comp int64
	if rows.Next() {
		if err := rows.Scan(&reqs, &prompt, &comp); err != nil {
			return nil, err
		}
	}
	return map[string]int64{"requests": reqs, "prompt_tokens": prompt, "completion_tokens": comp}, nil
}

func jobList(db *sql.DB) (any, error) {
	rows, err := db.Query(`SELECT id, kind, project, status, gpus, submitted_at, updated_at FROM jobs ORDER BY submitted_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, kind, project, status, sub, upd string
		var gpus int
		if err := rows.Scan(&id, &kind, &project, &status, &gpus, &sub, &upd); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "kind": kind, "project": project, "status": status, "gpus": gpus, "submitted_at": sub, "updated_at": upd})
	}
	return out, rows.Err()
}

// ---------- C06 扩缩容（控制台装配处持有 Scaler）----------

func pickLauncher(kind, namespace string) jobs.Launcher {
	switch kind {
	case "docker":
		log.Printf("Launcher：docker（dev 单机 + DOCKER_HOST 远端 train）")
		return launcher.NewDocker(nil)
	case "k8s":
		log.Printf("Launcher：k8s（Indexed Job，namespace=%s）", namespace)
		return launcher.NewK8s(nil, namespace)
	default:
		return nopLauncher{} // 提交报「部署层未接入」，控制台仍可浏览全部功能
	}
}

type nopLauncher struct{}

func (nopLauncher) Start(jobID string, spec *jobs.Spec, nodes []string) ([]string, string, error) {
	return nil, "", fmt.Errorf("部署层未接入容器运行时（docker/k8s Launcher）")
}
func (nopLauncher) EnvFor(jobID string, spec *jobs.Spec, nodes []string, rank int) map[string]string {
	return jobs.TrainEnv(spec, nodes, rank)
}
func (nopLauncher) Stop(handles []string) error                  { return nil }
func (nopLauncher) Logs(handle string, tail int) (string, error) { return "", nil }

func splitComma(s string) []string {
	var out []string
	for _, p := range splitStr(s, ",") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitStr(s, sep string) []string {
	var out []string
	start := 0
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] == sep {
			out = append(out, s[start:i])
			start = i + len(sep)
			i += len(sep) - 1
		}
	}
	out = append(out, s[start:])
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

var _ = os.Getenv

// monitorObserver 观测源：request_traces 现算（每请求一个 span，含 total_ms/err_code）。
// 旧实现读 monitor series engine.p99/<route>，但代码库无写入方（series 恒空）→
// 发布观察窗永远 no samples → min_samples 门禁恒失败。改为直接对 traces 现算：
// n=窗口 span 数、p99=total_ms 窗口 P99、错误率=err_code 非空占比。
type monitorObserver struct{ db *sql.DB }

func (m monitorObserver) Observe(route string, from time.Time) (int64, float64, float64, error) {
	rows, err := m.db.Query(`SELECT COALESCE(total_ms,0), err_code FROM request_traces
		WHERE route=? AND ts>=?`, route, from.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	var durs []float64
	var errs int64
	var n int64
	for rows.Next() {
		var d float64
		var ec string
		if err := rows.Scan(&d, &ec); err != nil {
			return 0, 0, 0, err
		}
		n++
		durs = append(durs, d)
		if ec != "" {
			errs++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, err
	}
	if n == 0 {
		return 0, 0, 0, fmt.Errorf("no samples")
	}
	sort.Float64s(durs)
	idx := int(float64(n-1) * 0.99)
	return n, durs[idx], float64(errs) / float64(n) * 100, nil
}

// gwHotWeights release→cloudgw 权重热更适配器（经引用容器取网关，兼容创建时序）。
type gwHotWeights struct {
	ref *struct{ gw *cloudgw.Gateway }
}

func (w gwHotWeights) SetWeights(route, newModel string, newWeight, oldWeight int) error {
	if w.ref == nil || w.ref.gw == nil {
		return fmt.Errorf("网关未配置，无法热更权重")
	}
	if err := w.ref.gw.SetRouteWeights(route, newModel, newWeight, oldWeight); err != nil {
		return err
	}
	snap, _ := w.ref.gw.RouteWeightsSnapshot(route)
	log.Printf("[release] 权重推进 %s: %s→%d%%（其余 %v）", route, newModel, newWeight, snap)
	return nil
}

// logWeights 网关未配置时的占位（发布单可编排演练，权重只记日志）。
type logWeights struct{ route string }

func (logWeights) SetWeights(route, newModel string, newWeight, oldWeight int) error {
	log.Printf("[release] 权重推进（占位，网关未配置） %s: new=%d%% old=%d%%", route, newWeight, oldWeight)
	return nil
}

// consoleAdmin /api/v1/* 扩展端点的管理 Key 校验（与 console 层同语义：
// X-API-Key 或 Bearer 命中 adminKeyList 即通过；失败已写 401 响应返回 false）。
func consoleAdmin(w http.ResponseWriter, r *http.Request, keys []string) bool {
	key := r.Header.Get("X-API-Key")
	if key == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			key = strings.TrimSpace(auth[7:])
		}
	}
	if key == "" {
		http.Error(w, "缺少管理 Key（X-API-Key）", 401)
		return false
	}
	for _, k := range keys {
		if k != "" && k == key {
			return true
		}
	}
	http.Error(w, "管理 Key 无效", 401)
	return false
}

// planSteps F-D1-02：编排计划步序列（JSON 友好）。
func planSteps(p *manifest.Plan) []string {
	if p == nil {
		return nil
	}
	return p.Steps
}

// trainMetricsIngest F-T-05 采集适配器：jobs.MetricsCollector → monitor.Store。
type trainMetricsIngest struct {
	mon *monitor.Store
}

func (t trainMetricsIngest) IngestTrainMetrics(jobID string, samples []jobs.MetricsSample) error {
	if t.mon == nil || len(samples) == 0 {
		return nil
	}
	last := samples[len(samples)-1]
	now := time.Now()
	pts := []monitor.Point{
		{TS: now, Series: "train.loss/" + jobID, Value: last.Loss, Tags: map[string]string{"job": jobID}},
	}
	if last.TokensPerS > 0 {
		pts = append(pts, monitor.Point{TS: now, Series: "train.throughput/" + jobID, Value: last.TokensPerS, Tags: map[string]string{"job": jobID}})
	}
	if last.GPUUtil > 0 {
		pts = append(pts, monitor.Point{TS: now, Series: "train.gpu_util/" + jobID, Value: last.GPUUtil, Tags: map[string]string{"job": jobID}})
	}
	_, err := t.mon.Ingest(pts, nil)
	return err
}

// evalSetSpec 发布评测集清单项（F-D1-04 通用 + F-D7-04 行业）。
type evalSetSpec struct {
	Path        string  `json:"path"`
	Type        string  `json:"type"`          // general / medical / 院内业务标签
	MinPassRate float64 `json:"min_pass_rate"` // 0 = 默认 80
}
