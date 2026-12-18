// Package launcher 实现云端 Launcher（PRD v2.0 N-8，对标补齐收尾；对标 dstack 的任务运行层）。
//
// 两种运行时：
//
//	DockerLauncher：docker CLI。dev 单机起 1 个 SSH 容器（随机宿主端口映射 22）；
//	train 按 rank 起容器，多机经 DOCKER_HOST=ssh://<node>（docker 原生远端）。
//	K8sLauncher：kubectl apply 一个 Indexed Job（completions=nodes，rank 经
//	job-completion-index annotation 的 fieldRef 注入）+ headless Service
//	（MASTER_NODE_IP=PIME 语义的 DNS 名，Pod 间互通不依赖调度结果 IP）。
//
// 共同约定（与 jobs/jobs.EnvFor 对齐）：
//   - 训练环境变量族 PIME_*（Master/Port/Nodes/Rank/NCCL），由 jobs.TrainEnv 计算，
//     Launcher 只补运行时特有项（k8s 的 DNS 化 master 地址）
//   - dataset 统一挂 /workspace/dataset（PIME_DATASET_PATH），volume 挂 /workspace/volume
//   - dev 无 command → sleep infinity 常驻等 SSH（dstack 语义）；train 无 command 明确报错
//
// Runner 抽象把「在本机/远端执行一条命令」与实现分离：测试注入 fake Runner 断言
// 命令行与 manifest 内容；生产 DockerLauncher 用 LocalRunner（多机走 DOCKER_HOST），
// K8sLauncher 用 LocalRunner 执行 kubectl。
package launcher

import (
	"fmt"
	"sort"
	"strings"

	"ai-stack-cloud/internal/jobs"
)

// Runner 在 host（"" = 本机）上执行一条 shell 命令，返回合并输出。
type Runner interface {
	Run(host, cmd string) (string, error)
}

// DatasetMountPath / VolumeMountPath 容器内挂载点（N-6 规范落地点）。
const (
	DatasetMountPath = "/workspace/dataset"
	VolumeMountPath  = "/workspace/volume"
	WorkspaceDir     = "/workspace"
)

// jobName 实例/资源命名（docker 容器名与 k8s Job 名同规则）。
func jobName(jobID string, rank int) string {
	return fmt.Sprintf("pime-%s-r%d", jobID, rank)
}

// k8sJobName Indexed Job 名（不带 rank）。
func k8sJobName(jobID string) string { return "pime-" + jobID }

// envList 环境变量表 → 排序后的 -e K=V 片段（顺序确定性便于测试与复现）。
func envList(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, "-e", fmt.Sprintf("%s=%s", k, env[k]))
	}
	return out
}

// shellQuote 单引号包裹（内部 ' → '\”），防注入也保证带空格命令完整传递。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// taskCommand dev 常驻 / train 用户命令（含无命令的明确报错）。
func taskCommand(spec *jobs.Spec) (string, error) {
	if spec.Kind == "train" {
		if strings.TrimSpace(spec.Command) == "" {
			return "", fmt.Errorf("train 任务 command 必填（Launcher 不代填默认命令）")
		}
		return spec.Command, nil
	}
	// dev：无命令常驻（等 SSH），有命令先常驻后台再执行（容器退出即环境销毁）
	if strings.TrimSpace(spec.Command) == "" {
		return "sleep infinity", nil
	}
	return fmt.Sprintf("sleep infinity & %s", spec.Command), nil
}

// volumeFlags 挂载参数（docker -v 形态）：dataset（N-6 规范路径）+ volume。
// dataset/volume 的宿主侧来源由部署配置给（host path 或卷名）；k8s 侧见 k8s.go。
func volumeFlags(spec *jobs.Spec) []string {
	var out []string
	if spec.Dataset != "" {
		out = append(out, "-v", fmt.Sprintf("%s:%s", spec.Dataset, DatasetMountPath))
	}
	if spec.Volume != "" {
		out = append(out, "-v", fmt.Sprintf("%s:%s", spec.Volume, VolumeMountPath))
	}
	return out
}

// workspaceFlags 容器工作目录。
func workspaceFlags() []string {
	return []string{"-w", WorkspaceDir}
}

// gpuFlags docker GPU 透传（spec.GPUs = 每节点卡数）。
func gpuFlags(spec *jobs.Spec) []string {
	return []string{"--gpus", fmt.Sprint(spec.GPUs)}
}

// sshPublishFlags dev 任务映射容器 22 到宿主随机端口（127.0.0.1 绑定，不外露）。
func sshPublishFlags(spec *jobs.Spec) []string {
	if spec.Kind == "dev" && spec.SSH {
		return []string{"-p", "127.0.0.1::22"}
	}
	return nil
}

// labelFlags 实例标签（docker 形态；k8s 侧转 labels 段）。
func labelFlags(jobID string, spec *jobs.Spec, rank int) []string {
	return []string{
		"--label", fmt.Sprintf("pime.job=%s", jobID),
		"--label", fmt.Sprintf("pime.project=%s", spec.Project),
		"--label", fmt.Sprintf("pime.kind=%s", spec.Kind),
		"--label", fmt.Sprintf("pime.rank=%d", rank),
	}
}

// dockerRunArgs 组装一次 docker run 的完整参数（不含 "docker" 前缀）。
func dockerRunArgs(jobID string, spec *jobs.Spec, rank int, env map[string]string) ([]string, error) {
	cmd, err := taskCommand(spec)
	if err != nil {
		return nil, err
	}
	args := []string{
		"run", "-d",
		"--name", jobName(jobID, rank),
		"--hostname", jobName(jobID, rank),
	}
	args = append(args, gpuFlags(spec)...)
	args = append(args, "--shm-size", "8g") // 多卡训练 NCCL 共享内存常规值
	args = append(args, volumeFlags(spec)...)
	args = append(args, sshPublishFlags(spec)...)
	args = append(args, workspaceFlags()...)
	args = append(args, labelFlags(jobID, spec, rank)...)
	args = append(args, envList(env)...)
	// shell 选择：alpine/busybox 系镜像无 bash，统一用 sh -c（POSIX 兼容，两者都有）。
	// taskCommand 生成的是 sh 兼容语法（sleep infinity & cmd）。
	args = append(args, spec.Image, "sh", "-c", cmd)
	return args, nil
}

// dockerRunCommand 完整命令行（host 非空经 DOCKER_HOST=ssh:// 远端执行）。
func dockerRunCommand(host string, args []string) string {
	docker := "docker " + strings.Join(quoteArgs(args), " ")
	if host != "" {
		return fmt.Sprintf("DOCKER_HOST=ssh://%s %s", host, docker)
	}
	return docker
}

// quoteArgs 参数含空格/特殊字符时单引号化（docker CLI 层防护）。
func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if strings.ContainsAny(a, " '\"$") {
			out[i] = shellQuote(a)
		} else {
			out[i] = a
		}
	}
	return out
}
