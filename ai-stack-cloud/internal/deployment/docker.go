package deployment

// docker.go：DockerReplicaLauncher（docker CLI 拉起推理引擎副本）。
//
// 每个副本一个容器：pime-dep-<部署名>-<序号>，宿主机端口 <port> → 容器 8000。
// 远端节点经 DOCKER_HOST=ssh://<host>（与 jobs 的 DockerLauncher 同一 Runner 约定）。

import (
	"fmt"
	"strconv"
	"strings"

	"ai-stack-cloud/internal/engineadapter"
	"ai-stack-cloud/internal/engines"
)

// Runner 命令执行（host 非空时走 DOCKER_HOST=ssh://host；与 launcher.Runner 同构）。
type Runner interface {
	Run(host, cmd string) (string, error)
}

// DockerReplicaLauncher 用 docker CLI 拉起推理副本。
type DockerReplicaLauncher struct {
	Runner Runner
	// OTELEndpoint 引擎侧 OTLP 接收端点（D1；空=不注入）
	OTELEndpoint string
}

// replicaContainerName 容器名（部署名已校验为小写字母数字._-）。
func replicaContainerName(deployment string, idx int) string {
	return "pime-dep-" + deployment + "-" + strconv.Itoa(idx)
}

// defaultEngineImage 引擎默认镜像（engines 注册表）。
func defaultEngineImage(engine string) string {
	if b, ok := engines.Default().Get(engine); ok && b.Image != "" {
		return b.Image
	}
	return "vllm/vllm-openai:latest"
}

// serveArgs 引擎侧启动参数（容器内监听 0.0.0.0:8000；宿主机端口由 -p 映射）。
func serveArgs(spec ReplicaSpec) []string {
	port := 8000
	gpus := spec.GPUsPerReplica
	if gpus < 1 {
		gpus = 1
	}
	ctx := spec.CtxLen
	if ctx <= 0 {
		ctx = 4096
	}
	switch spec.Engine {
	case "llamacpp":
		args := []string{"-m", spec.ModelPath, "--host", "0.0.0.0", "--port", strconv.Itoa(port), "-c", strconv.Itoa(ctx), "-ngl", "99"}
		return append(args, spec.ExtraArgs...)
	case "sglang":
		args := []string{"python", "-m", "sglang.launch_server", "--model-path", spec.ModelPath, "--host", "0.0.0.0",
			"--port", strconv.Itoa(port), "--tp", strconv.Itoa(gpus), "--context-length", strconv.Itoa(ctx)}
		return append(args, spec.ExtraArgs...)
	default: // vllm
		args := []string{"--model", spec.ModelPath, "--served-model-name", spec.Deployment, "--host", "0.0.0.0",
			"--port", strconv.Itoa(port), "--tensor-parallel-size", strconv.Itoa(gpus), "--max-model-len", strconv.Itoa(ctx)}
		if spec.GpuMemUtil > 0 {
			args = append(args, "--gpu-memory-utilization", strconv.FormatFloat(spec.GpuMemUtil, 'f', -1, 64))
		}
		return append(args, spec.ExtraArgs...)
	}
}

// shellQuote 单引号转义（bash -c 执行）。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// dockerRunCommand 组装 docker run 命令。
func (d *DockerReplicaLauncher) dockerRunCommand(spec ReplicaSpec, name, image string, args []string) string {
	var b strings.Builder
	b.WriteString("docker run -d --name " + name + " --restart unless-stopped")
	if len(spec.GPUIndexes) > 0 {
		devs := make([]string, len(spec.GPUIndexes))
		for i, g := range spec.GPUIndexes {
			devs[i] = strconv.Itoa(g)
		}
		b.WriteString(" --gpus '\"device=" + strings.Join(devs, ",") + "\"'")
	}
	b.WriteString(" -p " + strconv.Itoa(spec.Port) + ":8000 --shm-size=16g")
	if spec.ModelPath != "" {
		b.WriteString(" -v " + shellQuote(spec.ModelPath+":"+spec.ModelPath+":ro"))
	}
	if d.OTELEndpoint != "" {
		for k, v := range engineadapter.OTELJoinEnv(d.OTELEndpoint, spec.Engine, "deployment:"+spec.Deployment) {
			b.WriteString(" -e " + shellQuote(k+"="+v))
		}
	}
	b.WriteString(" " + shellQuote(image))
	for _, a := range args {
		b.WriteString(" " + shellQuote(a))
	}
	return b.String()
}

// Start 拉起副本容器，返回句柄（容器名）。
func (d *DockerReplicaLauncher) Start(spec ReplicaSpec) (string, error) {
	if d.Runner == nil {
		return "", fmt.Errorf("DockerReplicaLauncher.Runner 未配置")
	}
	if spec.Port <= 0 {
		return "", fmt.Errorf("副本端口无效: %d", spec.Port)
	}
	name := replicaContainerName(spec.Deployment, spec.Index)
	// 幂等重试：同名残留容器先清理（失败忽略）
	_, _ = d.Runner.Run(spec.NodeHost, "docker rm -f "+name+" >/dev/null 2>&1")
	image := spec.Image
	if image == "" {
		image = defaultEngineImage(spec.Engine)
	}
	cmd := d.dockerRunCommand(spec, name, image, serveArgs(spec))
	out, err := d.Runner.Run(spec.NodeHost, cmd)
	if err != nil {
		return "", fmt.Errorf("docker run 失败（node=%s）: %s", spec.NodeHost, strings.TrimSpace(out))
	}
	return name, nil
}

// Stop 停止并删除副本容器（幂等）。
func (d *DockerReplicaLauncher) Stop(handle string) error {
	if d.Runner == nil || handle == "" {
		return nil
	}
	_, _ = d.Runner.Run("", "docker rm -f "+handle+" >/dev/null 2>&1")
	return nil
}
