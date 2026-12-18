package deployment

// k8s.go：K8sReplicaLauncher（kubectl 拉起推理副本 Pod）。
//
// 每个副本一个裸 Pod（restartPolicy: Never —— 重启语义由 Controller 统一管：
// 探活失败 → failed → 退避重启 → 重新 apply），形态对齐 gpu01 已验证的 vllm-qwen05b Pod：
//   - nodeSelector kubernetes.io/hostname=<节点>（调度器选出的节点）
//   - resources.limits nvidia.com/gpu: <TP>
//   - hostPort = 调度端口（容器内 8000）
//   - hostPath 挂载模型目录（与 modelctl 池路径同路径）
//   - tolerations nvidia.com/gpu NoSchedule
//   - vllm：command python3 -m vllm.entrypoints.openai.api_server（官方镜像默认 entrypoint 版本不一，显式指定）

import (
	"encoding/json"
	"fmt"
	"strings"
)

// K8sReplicaLauncher kubectl 驱动（在本机执行 kubectl，指向集群 kubeconfig）。
type K8sReplicaLauncher struct {
	Runner    Runner
	Namespace string
}

// podName K8s 资源名（≤63 字符，小写字母数字与 -）。
func podName(deployment string, idx int) string {
	name := replicaContainerName(deployment, idx)
	if len(name) > 63 {
		name = name[:63]
	}
	name = strings.TrimRight(name, "-")
	return name
}

// k8sArgs vllm 需要显式 command；其它引擎沿用镜像 entrypoint。
func (k *K8sReplicaLauncher) commandFor(engine string) []string {
	if engine == "vllm" || engine == "" {
		return []string{"python3", "-m", "vllm.entrypoints.openai.api_server"}
	}
	return nil
}

// Manifest 生成副本 Pod manifest。
func (k *K8sReplicaLauncher) Manifest(spec ReplicaSpec) (string, error) {
	if spec.Port <= 0 {
		return "", fmt.Errorf("副本端口无效: %d", spec.Port)
	}
	image := spec.Image
	if image == "" {
		image = defaultEngineImage(spec.Engine)
	}
	name := podName(spec.Deployment, spec.Index)
	args := serveArgs(spec)
	argsJSON, _ := json.Marshal(args)
	gpus := spec.GPUsPerReplica
	if gpus < 1 {
		gpus = 1
	}
	node := spec.NodeID
	if node == "" {
		node = spec.NodeHost
	}
	var b strings.Builder
	b.WriteString("apiVersion: v1\nkind: Pod\nmetadata:\n")
	fmt.Fprintf(&b, "  name: %s\n  namespace: %s\n  labels:\n    app: pime-deployment\n    pime.deployment: %s\n    pime.replica: %q\n",
		name, k.namespace(), yamlScalar(spec.Deployment), fmt.Sprint(spec.Index))
	b.WriteString("spec:\n  restartPolicy: Never\n")
	if node != "" {
		fmt.Fprintf(&b, "  nodeSelector:\n    kubernetes.io/hostname: %s\n", yamlScalar(node))
	}
	b.WriteString("  tolerations:\n  - key: nvidia.com/gpu\n    operator: Exists\n    effect: NoSchedule\n")
	b.WriteString("  containers:\n  - name: engine\n")
	fmt.Fprintf(&b, "    image: %s\n    imagePullPolicy: IfNotPresent\n", yamlScalar(image))
	if cmd := k.commandFor(spec.Engine); len(cmd) > 0 {
		cmdJSON, _ := json.Marshal(cmd)
		fmt.Fprintf(&b, "    command: %s\n", cmdJSON)
	}
	fmt.Fprintf(&b, "    args: %s\n", argsJSON)
	fmt.Fprintf(&b, "    ports:\n    - containerPort: 8000\n      hostPort: %d\n", spec.Port)
	fmt.Fprintf(&b, "    resources:\n      limits:\n        nvidia.com/gpu: %q\n", fmt.Sprint(gpus))
	if spec.ModelPath != "" {
		fmt.Fprintf(&b, "    volumeMounts:\n    - name: model\n      mountPath: %s\n      readOnly: true\n", yamlScalar(spec.ModelPath))
		b.WriteString("  volumes:\n  - name: model\n    hostPath:\n")
		fmt.Fprintf(&b, "      path: %s\n      type: Directory\n", yamlScalar(spec.ModelPath))
	}
	return b.String(), nil
}

func (k *K8sReplicaLauncher) namespace() string {
	if k.Namespace == "" {
		return "pime"
	}
	return k.Namespace
}

// yamlScalar 安全标量（含特殊字符时用 JSON 双引号形式，YAML 1.2 兼容）。
func yamlScalar(s string) string {
	ok := s != ""
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/') {
			ok = false
			break
		}
	}
	if ok {
		return s
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// Start 创建副本 Pod（幂等：先删同名再 apply）。返回句柄 = Pod 名。
func (k *K8sReplicaLauncher) Start(spec ReplicaSpec) (string, error) {
	if k.Runner == nil {
		return "", fmt.Errorf("K8sReplicaLauncher.Runner 未配置")
	}
	manifest, err := k.Manifest(spec)
	if err != nil {
		return "", err
	}
	name := podName(spec.Deployment, spec.Index)
	ns := k.namespace()
	// 幂等重试：同名残留先删（失败忽略）
	_, _ = k.Runner.Run("", fmt.Sprintf("kubectl -n %s delete pod %s --ignore-not-found >/dev/null 2>&1", ns, name))
	cmd := fmt.Sprintf("kubectl -n %s apply -f - <<'PIME_DEP_EOF'\n%s\nPIME_DEP_EOF", ns, manifest)
	out, err := k.Runner.Run("", cmd)
	if err != nil {
		return "", fmt.Errorf("kubectl apply 失败（node=%s）: %s", spec.NodeHost, strings.TrimSpace(out))
	}
	return name, nil
}

// Stop 删除副本 Pod（幂等）。
func (k *K8sReplicaLauncher) Stop(handle string) error {
	if k.Runner == nil || handle == "" {
		return nil
	}
	_, _ = k.Runner.Run("", fmt.Sprintf("kubectl -n %s delete pod %s --ignore-not-found >/dev/null 2>&1", k.namespace(), handle))
	return nil
}
