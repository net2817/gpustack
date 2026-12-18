package jobs

// dataset_test.go：N-6 dataset 挂载规范（Spec 字段 + TrainEnv 注入）。

import (
	"strings"
	"testing"
)

func TestDatasetEnv(t *testing.T) {
	env := TrainEnv(&Spec{Name: "lora-med", Project: "p", GPUs: 2, Nodes: 1,
		Dataset: "hf://datasets/prime/med-qa"}, []string{"10.0.0.1"}, 0)
	if env["PIME_DATASET"] != "hf://datasets/prime/med-qa" {
		t.Errorf("PIME_DATASET=%v", env["PIME_DATASET"])
	}
	if env["PIME_DATASET_PATH"] != "/workspace/dataset" {
		t.Errorf("PIME_DATASET_PATH=%v", env["PIME_DATASET_PATH"])
	}
	// 未填 dataset 不注入（避免误导脚本）
	env2 := TrainEnv(&Spec{Name: "dev", Project: "p", GPUs: 1, Nodes: 1}, []string{"10.0.0.1"}, 0)
	if _, ok := env2["PIME_DATASET_PATH"]; ok {
		t.Error("未填 dataset 不应注入 PIME_DATASET_PATH")
	}
}

func TestDatasetYAML(t *testing.T) {
	spec, err := ParseSpec([]byte(strings.Join([]string{
		"kind: train",
		"project: p",
		"image: train-img",
		"gpus: 2",
		"dataset: hf://datasets/prime/med-qa",
		"command: torchrun train_lora.py --dataset $PIME_DATASET_PATH",
	}, "\n")))
	if err != nil {
		t.Fatalf("ParseSpec: %v", err)
	}
	if spec.Dataset != "hf://datasets/prime/med-qa" {
		t.Errorf("Dataset=%q", spec.Dataset)
	}
}
