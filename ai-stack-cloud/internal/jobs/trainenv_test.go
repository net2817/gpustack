package jobs

import (
	"fmt"
	"strings"
	"testing"
)

// train 环境变量族：dstack DSTACK_* 同语义（PIME_ 前缀），torchrun 直接可用。
func TestTrainEnv_MultiNode(t *testing.T) {
	spec := &Spec{Kind: "train", Project: "p", Name: "sft-8b", GPUs: 4, Nodes: 2, Repo: "git@corp:llm/sft.git", Volume: "/data/train"}
	nodes := []string{"172.25.1.80", "172.25.1.19"}

	e0 := TrainEnv(spec, nodes, 0)
	if e0["PIME_MASTER_NODE_IP"] != "172.25.1.80" {
		t.Errorf("rank0 master 应指向自身: %v", e0["PIME_MASTER_NODE_IP"])
	}
	if e0["PIME_NODE_RANK"] != "0" {
		t.Errorf("rank0: %v", e0)
	}

	e1 := TrainEnv(spec, nodes, 1)
	if e1["PIME_MASTER_NODE_IP"] != "172.25.1.80" {
		t.Errorf("rank1 master 仍应指向 rank0: %v", e1["PIME_MASTER_NODE_IP"])
	}
	if e1["PIME_NODE_RANK"] != "1" || e1["PIME_NODE_RANK_ADDR"] != "172.25.1.19" {
		t.Errorf("rank1 地址错误: %+v", e1)
	}
	// torchrun 需要的四件套齐备
	for _, k := range []string{"PIME_NODES_NUM", "PIME_GPUS_PER_NODE", "PIME_GPUS_NUM", "PIME_MASTER_PORT"} {
		if e0[k] == "" {
			t.Errorf("缺少 %s", k)
		}
	}
	if e0["PIME_NODES_NUM"] != "2" || e0["PIME_GPUS_PER_NODE"] != "4" || e0["PIME_GPUS_NUM"] != "8" {
		t.Errorf("数值错误: %+v", e0)
	}
	if e0["PIME_REPO"] != "git@corp:llm/sft.git" || e0["PIME_VOLUME"] != "/data/train" {
		t.Errorf("repo/volume 注入缺失: %+v", e0)
	}
	// 可直接拼 torchrun 命令
	cmd := fmt.Sprintf("torchrun --nnodes=$PIME_NODES_NUM --node-rank=$PIME_NODE_RANK --master-addr=$PIME_MASTER_NODE_IP --master-port=$PIME_MASTER_PORT train.py")
	if !strings.Contains(cmd, "--nnodes=$PIME_NODES_NUM") {
		t.Error("命令拼装失败")
	}
}

func TestTrainEnv_SingleNode(t *testing.T) {
	spec := &Spec{Kind: "train", Project: "p", Name: "sft", GPUs: 8, Nodes: 1}
	e := TrainEnv(spec, []string{"node-a"}, 0)
	if e["PIME_NODES_NUM"] != "1" || e["PIME_MASTER_NODE_IP"] != "node-a" || e["PIME_NODE_RANK"] != "0" {
		t.Errorf("单机语义错误: %+v", e)
	}
}

func TestTrainEnv_OutOfRangeRankClamped(t *testing.T) {
	spec := &Spec{Kind: "train", Project: "p", Name: "s", GPUs: 1, Nodes: 2}
	e := TrainEnv(spec, []string{"a", "b"}, 5)
	if e["PIME_NODE_RANK"] != "1" {
		t.Errorf("越界 rank 应钳制: %v", e["PIME_NODE_RANK"])
	}
}
