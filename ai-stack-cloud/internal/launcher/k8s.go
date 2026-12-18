package launcher

// k8s.go：K8sLauncher（Indexed Job + headless Service，kubectl apply 提交）。
//
// 多机训练的 K8s 形态：
//   - Job completionMode=Indexed：completions=nodes，每个 Pod 的 rank 来自
//     job-completion-index annotation（fieldRef 注入 PIME_NODE_RANK）
//   - headless Service（clusterIP None）：PIME_MASTER_NODE_IP 固定为
//     pime-<job>-0.pime-<job>-svc 的 DNS 名（StatefulSet 式序号域名；
//     Indexed Job Pod 主机名不带序号，依赖 Service + Pod 序号约定由
//     下游 torchrun --nnodes/--node-rank 配合 PIME_NODES_IPS 解析）
//   - GPU 经 resources.limits nvidia.com/gpu；dataset/volume 走 hostPath（最小闭环），
//     PVC 化是部署侧增强不动接口
//
// 说明：单 Job 内 Pod 域名不含序号（与 StatefulSet 不同），MASTER 解析依赖
// Service 的 Pod 感知路由时序。最小闭环先用 hostPath + 单节点（nodes=1）
// 验证全链路，多机 Pod 间 DNS 互通在 k3s 真机联测时按实测调整（明确边界，
// 不假装已解决）。

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"ai-stack-cloud/internal/engineadapter"
	"ai-stack-cloud/internal/jobs"
)

// K8sLauncher kubectl 驱动。
type K8sLauncher struct {
	Runner       Runner
	Namespace    string // 默认 pime
	OTELEndpoint string // 引擎 OTLP 端点（D1；空=不注入）
}

// SetOTELEndpoint 注入引擎 OTLP 端点。
func (k *K8sLauncher) SetOTELEndpoint(ep string) { k.OTELEndpoint = ep }

// NewK8s 创建（nil Runner → LocalRunner）。
func NewK8s(r Runner, namespace string) *K8sLauncher {
	if r == nil {
		r = LocalRunner{}
	}
	if namespace == "" {
		namespace = "pime"
	}
	return &K8sLauncher{Runner: r, Namespace: namespace}
}

// EnvFor k8s 特化：MASTER_NODE_IP/NODES_IPS 用 Service DNS 名（Pod IP 调度期不可知）。
func (k *K8sLauncher) EnvFor(jobID string, spec *jobs.Spec, assignedNodes []string, rank int) map[string]string {
	env := jobs.TrainEnv(spec, assignedNodes, rank)
	for kk, vv := range engineadapter.OTELJoinEnv(k.OTELEndpoint, spec.Image, jobID) {
		env[kk] = vv
	}
	svc := k8sJobName(jobID) + "-svc"
	env["PIME_MASTER_NODE_IP"] = fmt.Sprintf("%s-0.%s", k8sJobName(jobID), svc)
	nodes := make([]string, spec.Nodes)
	for i := range nodes {
		nodes[i] = fmt.Sprintf("%s-%d.%s", k8sJobName(jobID), i, svc)
	}
	env["PIME_NODES_IPS"] = strings.Join(nodes, "\n")
	env["PIME_NODE_RANK_ADDR"] = nodes[rank]
	return env
}

// Start 生成 manifest 并 kubectl apply；handles = "job/<name>#<rank>" 形态。
func (k *K8sLauncher) Start(jobID string, spec *jobs.Spec, assignedNodes []string) ([]string, string, error) {
	if _, err := taskCommand(spec); err != nil {
		return nil, "", err
	}
	manifest, err := k.Manifest(jobID, spec, assignedNodes)
	if err != nil {
		return nil, "", err
	}
	cmd := fmt.Sprintf("kubectl -n %s apply -f - <<'PIME_EOF'\n%s\nPIME_EOF", k.Namespace, manifest)
	if out, err := k.Runner.Run("", cmd); err != nil {
		// 失败时把 manifest 落盘（诊断用；/tmp 清理策略自然过期）
		_ = os.WriteFile(fmt.Sprintf("/tmp/pime-manifest-%s.yaml", jobID), []byte(manifest), 0644)
		return nil, "", fmt.Errorf("kubectl apply 失败: %w（输出: %s）", err, out)
	}
	handles := make([]string, spec.Nodes)
	for rank := range handles {
		handles[rank] = fmt.Sprintf("job/%s#%d", k8sJobName(jobID), rank)
	}
	sshAddr := ""
	if spec.Kind == "dev" && spec.SSH {
		sshAddr = fmt.Sprintf("kubectl -n %s exec -it %s-0-xxxxx -- bash（Pod 名 kubectl get pods -l pime.job=%s）",
			k.Namespace, k8sJobName(jobID), jobID)
	}
	return handles, sshAddr, nil
}

// Stop 删除 Job（级联 Pod）与 Service。
func (k *K8sLauncher) Stop(handles []string) error {
	var jobNames []string
	seen := map[string]bool{}
	for _, h := range handles {
		name := strings.TrimSuffix(strings.TrimPrefix(h, "job/"), "#0")
		name = strings.Split(name, "#")[0]
		if !seen[name] {
			seen[name] = true
			jobNames = append(jobNames, name)
		}
	}
	var errs []string
	for _, j := range jobNames {
		if _, err := k.Runner.Run("", fmt.Sprintf("kubectl -n %s delete job %s --ignore-not-found", k.Namespace, j)); err != nil {
			errs = append(errs, err.Error())
		}
		if _, err := k.Runner.Run("", fmt.Sprintf("kubectl -n %s delete svc %s-svc --ignore-not-found", k.Namespace, j)); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("k8s 清理失败: %s", strings.Join(errs, "; "))
	}
	return nil
}

// Logs 经 kubectl logs 取（handle=job/<name>#<rank> → pod 前缀 <name>-<rank>-）。
func (k *K8sLauncher) Logs(handle string, tail int) (string, error) {
	parts := strings.SplitN(strings.TrimPrefix(handle, "job/"), "#", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("handle 形态应为 job/<name>#<rank>，得到 %q", handle)
	}
	job, rank := parts[0], parts[1]
	if tail <= 0 || tail > 5000 {
		tail = 200
	}
	// Indexed Job Pod 名 = <job>-<index>-<random>
	out, err := k.Runner.Run("", fmt.Sprintf(
		"kubectl -n %s logs --tail %d -l job-name=%s 2>&1 | head -%d", k.Namespace, tail, job, tail))
	_ = rank // 全 Job 日志（多 rank 汇聚），rank 前缀在行内自辨
	if err != nil && strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("取日志失败: %w", err)
	}
	return out, nil
}

// Manifest 生成 Service + Indexed Job 的 YAML（两文档拼接）。
func (k *K8sLauncher) Manifest(jobID string, spec *jobs.Spec, assignedNodes []string) (string, error) {
	cmd, err := taskCommand(spec)
	if err != nil {
		return "", err
	}
	env := k.EnvFor(jobID, spec, assignedNodes, 0) // rank0 基准；NODE_RANK 由 fieldRef 覆盖
	var b strings.Builder
	name := k8sJobName(jobID)
	svc := name + "-svc"

	// Service
	fmt.Fprintf(&b, `apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
  labels:
    pime.job: %s
    pime.project: %s
spec:
  clusterIP: None
  selector:
    pime.job: %s
---
`, svc, k.Namespace, jobID, spec.Project, jobID)

	// Job
	fmt.Fprintf(&b, `apiVersion: batch/v1
kind: Job
metadata:
  name: %s
  namespace: %s
  labels:
    pime.job: %s
    pime.project: %s
    pime.kind: %s
spec:
  completions: %d
  completionMode: Indexed
  backoffLimit: %d
  template:
    metadata:
      labels:
        pime.job: %s
        pime.project: %s
    spec:
      restartPolicy: OnFailure
      containers:
      - name: main
        image: %s
        workingDir: %s
        command: [bash, -lc]
        args:
        - %s
        env:
`, name, k.Namespace, jobID, spec.Project, spec.Kind, spec.Nodes, spec.MaxRetry, jobID, spec.Project, spec.Image, WorkspaceDir, yamlScalar(cmd))

	// env：静态项 + NODE_RANK fieldRef
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "PIME_NODE_RANK" || key == "PIME_NODE_RANK_ADDR" {
			continue // 动态注入
		}
		fmt.Fprintf(&b, "        - name: %s\n          value: %q\n", key, env[key])
	}
	fmt.Fprintf(&b, `        - name: PIME_NODE_RANK
          valueFrom:
            fieldRef:
              fieldPath: metadata.annotations['job-completion-index']
`)
	// NODE_RANK_ADDR 无法静态算（依赖 Pod 序号 DNS 与实际 index 一致性）：
	// Indexed Job 的 index 即 rank，脚本内可用 $PIME_NODE_RANK 自行拼
	// <job>-$PIME_NODE_RANK.<svc>；此处注入变量而非死值
	fmt.Fprintf(&b, `        - name: PIME_SVC_DNS
          value: %q
`, svc)

	// 资源与挂载（F-T-05 联测：GPUs=0 = 纯 CPU 任务，省略 GPU limits——
	// k8s 对 nvidia.com/gpu: 0 直接拒绝）
	if spec.GPUs > 0 {
		fmt.Fprintf(&b, `        resources:
          limits:
            nvidia.com/gpu: %d
`, spec.GPUs)
	}
	fmt.Fprintf(&b, "        volumeMounts:\n")
	if spec.Dataset != "" {
		fmt.Fprintf(&b, "        - name: dataset\n          mountPath: %s\n", DatasetMountPath)
	}
	if spec.Volume != "" {
		fmt.Fprintf(&b, "        - name: volume\n          mountPath: %s\n", VolumeMountPath)
	}
	b.WriteString("      volumes:\n")
	if spec.Dataset != "" {
		fmt.Fprintf(&b, "      - name: dataset\n        hostPath:\n          path: %s\n          type: Directory\n", spec.Dataset)
	}
	if spec.Volume != "" {
		fmt.Fprintf(&b, "      - name: volume\n        hostPath:\n          path: %s\n          type: Directory\n", spec.Volume)
	}
	return b.String(), nil
}

// yamlScalar 标量安全输出（含特殊字符时双引号包裹）。
func yamlScalar(s string) string {
	if strings.ContainsAny(s, ":#\n\"'{}[]&*!|>%@`") && !strings.HasPrefix(s, "\"") {
		return fmt.Sprintf("%q", s)
	}
	return s
}
