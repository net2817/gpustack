package launcher

// launcher_test.go：fake Runner 断言 docker 命令行与 k8s manifest 内容。

import (
	"fmt"
	"strings"
	"testing"

	"ai-stack-cloud/internal/jobs"
)

// captureRunner 记录每次执行的 host 与命令。
type captureRunner struct {
	calls  []string // "host|cmd"
	failOn string   // 包含此串的命令报错（模拟 docker 失败）
}

func (c *captureRunner) Run(host, cmd string) (string, error) {
	c.calls = append(c.calls, host+"|"+cmd)
	if c.failOn != "" && strings.Contains(cmd, c.failOn) {
		return "", fmt.Errorf("模拟失败")
	}
	if strings.Contains(cmd, "docker port") {
		return "22/tcp -> 127.0.0.1:32768\n", nil
	}
	return "", nil
}

func trainSpec() *jobs.Spec {
	return &jobs.Spec{Kind: "train", Project: "med-ai", Name: "lora-med", Image: "train-img:v1",
		GPUs: 4, Nodes: 2, Command: "torchrun --nnodes=$PIME_NODES_NUM train.py --data $PIME_DATASET_PATH",
		Dataset: "/data/med-qa", Volume: "/data/vol1", MaxRetry: 1}
}

func devSpec() *jobs.Spec {
	return &jobs.Spec{Kind: "dev", Project: "med-ai", Name: "devbox", Image: "dev-img:v2",
		GPUs: 1, Nodes: 1, SSH: true, IdleTTL: 30}
}

func TestDockerTrainRunArgs(t *testing.T) {
	l := NewDocker(&captureRunner{})
	spec := trainSpec()
	nodes := []string{"10.10.1.80", "10.10.1.81"}
	handles, sshAddr, err := l.Start("job-abc", spec, nodes)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(handles) != 2 || handles[0] != "pime-job-abc-r0" || handles[1] != "pime-job-abc-r1" {
		t.Errorf("handles=%v", handles)
	}
	if sshAddr != "" {
		t.Errorf("train 不应返回 sshAddr: %q", sshAddr)
	}
	// 两个 rank 都经 DOCKER_HOST（assignedNodes 是真实节点 IP，云端控制面不与节点同机）
	foundR0, foundR1 := false, false
	for _, call := range l.Runner.(*captureRunner).calls {
		if strings.Contains(call, "pime-job-abc-r1") && strings.HasPrefix(call, "10.10.1.81|DOCKER_HOST=ssh://10.10.1.81 docker run") {
			foundR1 = true
		}
		if strings.Contains(call, "pime-job-abc-r0") && strings.HasPrefix(call, "10.10.1.80|DOCKER_HOST=ssh://10.10.1.80 docker run") {
			foundR0 = true
		}
	}
	if !foundR0 || !foundR1 {
		t.Errorf("两 rank 都应经各自节点 DOCKER_HOST 拉起: %v", l.Runner.(*captureRunner).calls)
	}
	// 关键参数齐全（任一 rank 抽查）
	joined := l.Runner.(*captureRunner).calls[0]
	for _, want := range []string{"--gpus 4", "--shm-size 8g", "-v /data/med-qa:/workspace/dataset",
		"-v /data/vol1:/workspace/volume", "-w /workspace",
		"pime.job=job-abc", "pime.rank=0", "train-img:v1", "sh -c"} {
		if !strings.Contains(joined, want) {
			t.Errorf("命令缺 %q: %s", want, joined)
		}
	}
	// 训练环境变量族注入
	for _, want := range []string{"PIME_MASTER_NODE_IP=10.10.1.80", "PIME_NODE_RANK=0", "PIME_NODES_NUM=2",
		"PIME_GPUS_PER_NODE=4", "PIME_DATASET_PATH=/workspace/dataset"} {
		if !strings.Contains(joined, want) {
			t.Errorf("缺环境变量 %q", want)
		}
	}
}

func TestDockerDevSSH(t *testing.T) {
	l := NewDocker(&captureRunner{})
	handles, sshAddr, err := l.Start("job-dev", devSpec(), []string{"local"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(handles) != 1 {
		t.Fatalf("handles=%v", handles)
	}
	if sshAddr != "ssh root@127.0.0.1 -p 32768" {
		t.Errorf("sshAddr=%q", sshAddr)
	}
	call := l.Runner.(*captureRunner).calls[0]
	if !strings.Contains(call, "-p 127.0.0.1::22") {
		t.Errorf("dev+SSH 应映射 22 端口: %s", call)
	}
	if !strings.Contains(call, "sleep infinity") {
		t.Errorf("dev 无命令应常驻: %s", call)
	}
}

func TestDockerTrainNoCommandFails(t *testing.T) {
	l := NewDocker(&captureRunner{})
	spec := trainSpec()
	spec.Command = ""
	if _, _, err := l.Start("job-x", spec, []string{"local", "local"}); err == nil || !strings.Contains(err.Error(), "command 必填") {
		t.Errorf("train 无 command 应报错: %v", err)
	}
}

func TestDockerStartFailRollback(t *testing.T) {
	r := &captureRunner{failOn: "pime-job-y-r1"} // rank1 失败
	l := NewDocker(r)
	spec := trainSpec()
	if _, _, err := l.Start("job-y", spec, []string{"local", "local"}); err == nil {
		t.Fatal("rank1 失败应报错")
	}
	// 回滚：rank0 容器应被 rm -f
	foundRollback := false
	for _, c := range r.calls {
		if strings.Contains(c, "docker rm -f pime-job-y-r0") {
			foundRollback = true
		}
	}
	if !foundRollback {
		t.Errorf("失败后应回滚已拉起容器: %v", r.calls)
	}
}

func TestDockerStopAndLogs(t *testing.T) {
	r := &captureRunner{}
	l := NewDocker(r)
	if err := l.Stop([]string{"pime-a-r0", "pime-a-r1"}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(r.calls) != 2 {
		t.Fatalf("应 2 条 rm 命令: %v", r.calls)
	}
	if _, err := l.Logs("pime-a-r0", 100); err != nil {
		t.Errorf("Logs: %v", err)
	}
	if !strings.Contains(r.calls[2], "docker logs --tail 100 pime-a-r0") {
		t.Errorf("日志命令不符: %s", r.calls[2])
	}
}

func TestK8sManifest(t *testing.T) {
	k := NewK8s(&captureRunner{}, "pime")
	spec := trainSpec()
	m, err := k.Manifest("job-k", spec, []string{"ignored-a", "ignored-b"})
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	for _, want := range []string{
		"name: pime-job-k-svc",
		"clusterIP: None",
		"kind: Job",
		"completions: 2",
		"completionMode: Indexed",
		"backoffLimit: 1",
		"image: train-img:v1",
		"nvidia.com/gpu: 4",
		"name: PIME_MASTER_NODE_IP",
		`value: "pime-job-k-0.pime-job-k-svc"`, 
		"PIME_NODE_RANK",
		"job-completion-index",
		"mountPath: /workspace/dataset",
		"path: /data/med-qa",
		"torchrun --nnodes=$PIME_NODES_NUM train.py",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest 缺 %q\n---\n%s", want, m)
		}
	}
	// NODE_RANK 不应是死值（fieldRef 注入）
	if strings.Contains(m, "value: 0\n") && strings.Contains(m, "name: PIME_NODE_RANK") &&
		!strings.Contains(m, "fieldPath: metadata.annotations['job-completion-index']") {
		t.Errorf("PIME_NODE_RANK 应走 fieldRef")
	}
}

func TestK8sStartStop(t *testing.T) {
	r := &captureRunner{}
	k := NewK8s(r, "pime")
	spec := trainSpec()
	handles, sshAddr, err := k.Start("job-k2", spec, []string{"a", "b"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(handles) != 2 || !strings.HasPrefix(handles[0], "job/pime-job-k2#") {
		t.Errorf("handles=%v", handles)
	}
	if sshAddr != "" {
		t.Errorf("train 不应返回 sshAddr")
	}
	applied := false
	for _, c := range r.calls {
		if strings.Contains(c, "kubectl -n pime apply -f -") && strings.Contains(c, "completionMode: Indexed") {
			applied = true
		}
	}
	if !applied {
		t.Errorf("应 kubectl apply 完整 manifest")
	}
	if err := k.Stop(handles); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	deleted := false
	for _, c := range r.calls {
		if strings.Contains(c, "delete job pime-job-k2") && strings.Contains(c, "--ignore-not-found") {
			deleted = true
		}
	}
	if !deleted {
		t.Errorf("Stop 应删除 Job")
	}
}

func TestK8sEnvFor(t *testing.T) {
	k := NewK8s(nil, "pime")
	env := k.EnvFor("job-z", trainSpec(), []string{"1.1.1.1", "2.2.2.2"}, 1)
	if env["PIME_MASTER_NODE_IP"] != "pime-job-z-0.pime-job-z-svc" {
		t.Errorf("master 应 DNS 化: %v", env["PIME_MASTER_NODE_IP"])
	}
	if env["PIME_NODE_RANK"] != "1" {
		t.Errorf("rank1 env=%v", env["PIME_NODE_RANK"])
	}
	if !strings.Contains(env["PIME_NODES_IPS"], "pime-job-z-1.pime-job-z-svc") {
		t.Errorf("NODES_IPS=%v", env["PIME_NODES_IPS"])
	}
}

func TestShellQuoting(t *testing.T) {
	if got := shellQuote("it's"); got != `'it'\''s'` {
		t.Errorf("quote=%q", got)
	}
	args := quoteArgs([]string{"run", "-e", "A=it's ok", "img"})
	if args[2] != `'A=it'\''s ok'` {
		t.Errorf("args=%v", args)
	}
}
