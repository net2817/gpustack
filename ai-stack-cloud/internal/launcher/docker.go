package launcher

// docker.go：DockerLauncher（dev/train 双形态，docker CLI 驱动）。

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"ai-stack-cloud/internal/engineadapter"
	"ai-stack-cloud/internal/jobs"
)

// LocalRunner 本机 shell 执行（host 非空时 docker 命令经 DOCKER_HOST 走远端）。
type LocalRunner struct{}

// Run 执行一条 shell 命令（bash -c）。
func (LocalRunner) Run(host, cmd string) (string, error) {
	full := cmd
	if host != "" && !strings.HasPrefix(cmd, "DOCKER_HOST=") {
		full = fmt.Sprintf("DOCKER_HOST=ssh://%s %s", host, cmd)
	}
	out, err := exec.Command("bash", "-c", full).CombinedOutput()
	return string(out), err
}

// DockerLauncher docker 运行时。
type DockerLauncher struct {
	Runner       Runner
	OTELEndpoint string // 引擎 OTLP 上报端点（D1；空=不注入）
}

// NewDocker 创建（nil Runner → LocalRunner）。
func NewDocker(r Runner) *DockerLauncher {
	if r == nil {
		r = LocalRunner{}
	}
	return &DockerLauncher{Runner: r}
}

// SetOTELEndpoint 注入引擎 OTLP 端点（server 启动后由 main 调用）。
func (d *DockerLauncher) SetOTELEndpoint(ep string) { d.OTELEndpoint = ep }

// EnvFor 满足 Launcher 契约（jobs.TrainEnv + OTEL 注入）。
func (d *DockerLauncher) EnvFor(jobID string, spec *jobs.Spec, assignedNodes []string, rank int) map[string]string {
	env := jobs.TrainEnv(spec, assignedNodes, rank)
	for k, v := range engineadapter.OTELJoinEnv(d.OTELEndpoint, spec.Image, jobID) {
		env[k] = v
	}
	return env
}

// Start 按 rank 逐个拉起容器。
// assignedNodes[rank] 为该 rank 的宿主机（docker CLI 经 DOCKER_HOST=ssh:// 操作远端 daemon）。
// 返回 handles=容器名列表；dev+SSH 时附带解析出的 SSH 连接串。
func (d *DockerLauncher) Start(jobID string, spec *jobs.Spec, assignedNodes []string) ([]string, string, error) {
	if len(assignedNodes) < spec.Nodes {
		return nil, "", fmt.Errorf("节点分配不足：需要 %d，得到 %d", spec.Nodes, len(assignedNodes))
	}
	var handles []string
	sshAddr := ""
	for rank := 0; rank < spec.Nodes; rank++ {
		host := ""
		if rank < len(assignedNodes) && assignedNodes[rank] != "local" {
			host = assignedNodes[rank]
		}
		env := d.EnvFor(jobID, spec, assignedNodes, rank)
		args, err := dockerRunArgs(jobID, spec, rank, env)
		if err != nil {
			_ = d.Stop(handles)
			return nil, "", err
		}
		out, err := d.Runner.Run(host, dockerRunCommand(host, args))
		if err != nil {
			_ = d.Stop(handles)
			return nil, "", fmt.Errorf("rank%d 容器拉起失败（host=%s）: %s", rank, hostOrLocal(host), strings.TrimSpace(out))
		}
		name := jobName(jobID, rank)
		handles = append(handles, name)
		if rank == 0 && spec.Kind == "dev" && spec.SSH {
			sshAddr = d.sshAddr(host, name)
		}
	}
	return handles, sshAddr, nil
}

// sshAddr 由 docker port 输出解析 SSH 连接串；解析失败回退 docker exec 指引。
func (d *DockerLauncher) sshAddr(host, name string) string {
	out, err := d.Runner.Run(host, fmt.Sprintf("docker port %s 22", name))
	if err == nil {
		// 形如 "22/tcp -> 127.0.0.1:32768"（可能多行，取第一个）
		for _, line := range strings.Split(out, "\n") {
			if i := strings.Index(line, "127.0.0.1:"); i >= 0 {
				p := strings.TrimSpace(line[i+len("127.0.0.1:"):])
				if port, perr := strconv.Atoi(p); perr == nil {
					return fmt.Sprintf("ssh root@127.0.0.1 -p %d", port)
				}
			}
		}
	}
	return fmt.Sprintf("docker exec -it %s bash（22 端口未映射，镜像可能无 sshd）", name)
}

// Stop 强删句柄对应容器（幂等：不存在的容器忽略）。
func (d *DockerLauncher) Stop(handles []string) error {
	var errs []string
	for _, h := range handles {
		if _, err := d.Runner.Run("", fmt.Sprintf("docker rm -f %s", h)); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", h, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("部分容器停止失败: %s", strings.Join(errs, "; "))
	}
	return nil
}

// Logs 取容器日志尾部。
func (d *DockerLauncher) Logs(handle string, tail int) (string, error) {
	if tail <= 0 || tail > 5000 {
		tail = 200
	}
	out, err := d.Runner.Run("", fmt.Sprintf("docker logs --tail %d %s 2>&1", tail, handle))
	if err != nil && strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("取日志失败: %w", err)
	}
	return out, nil
}

func hostOrLocal(host string) string {
	if host == "" {
		return "local"
	}
	return host
}
