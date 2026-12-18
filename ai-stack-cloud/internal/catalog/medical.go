// medical_catalog.go：F-D7-01 行业基模目录种子（医疗域，N4，P1）。
//
// 交付形态：catalog.json 扩展（LoadJSON 同名覆盖/追加语义，无需改内置种子）——
// 医疗域模型（MedGemma / OpenMed PII / 中文医疗基模）登记 Entry：hf:// repo、
// 参数量、位宽、上下文、推荐引擎、许可证与备注。
//
// 诚实声明：参数量与上下文按公开模型卡登记（2026-12 时点）；正式接入前须
// hf:// 拉取验证（通路已通，缺 GPU 部署窗口）。许可证栏强制——医疗场景
// 门控模型（gated）必须在 Notes 标注。
package catalog



// MedicalEntries F-D7-01 医疗行业模型目录种子。
// 设计参照 PRD §4.8：基础模型（MedGemma 百万级下载）+ 工具模型（OpenMed PII 20-34 万）。
var MedicalEntries = []Entry{
	// ---- 基础医疗 LLM ----
	{Name: "medgemma-4b-it", Family: "medgemma", Type: "llm",
		RepoHF: "google/medgemma-4b-it", ParamsB: 4, Bits: 16, CtxLen: 8192,
		Engine: "vllm", License: "gemma（商用需 Google 条款）",
		Notes: "医疗多模态（图文）； gated 模型需 HF token——下载前业务方确认条款"},
	{Name: "medgemma-27b-text", Family: "medgemma", Type: "llm",
		RepoHF: "google/medgemma-27b-text", ParamsB: 27, Bits: 16, CtxLen: 8192,
		Engine: "vllm", License: "gemma",
		Notes: "27B 纯文本医疗推理；gated 需 HF token；80GB 卡或 TP=2 起（24G 卡不可单卡部署）"},
	// ---- 医学 embedding / rerank（RAG 检索链）----
	{Name: "bge-medical-embed", Family: "bge", Type: "embedding",
		RepoHF: "Blueprint/BGE-medical-zh", ParamsB: 0.3, Bits: 16, CtxLen: 512,
		Engine: "vllm", License: "apache-2.0",
		Notes: "中文医学文本向量（病历检索 RAG 首选）"},
	// ---- 工具模型：PII 脱敏（F-D7-02 对接位）----
	{Name: "openmed-pii-deid", Family: "openmed", Type: "llm",
		RepoHF: "OpenMed/OpenMed-PII-MedicalNER", ParamsB: 0.4, Bits: 16, CtxLen: 4096,
		Engine: "vllm", License: "apache-2.0",
		Notes: "医疗 PII 命名实体识别（F-OB-06 观测合规的脱敏模型对接位；CPU 可跑）"},
	// ---- 中文医疗对话基模（国产路线参照）----
	{Name: "huatuo-26b", Family: "huatuo", Type: "llm",
		RepoHF: "FreedomIntelligence/HuatuoGPT-II-13B", ParamsB: 13, Bits: 16, CtxLen: 8192,
		Engine: "vllm", License: "research-only",
		Notes: "中文医疗对话（华佗 GPT）——research 许可证限制商用，替代品待选"},
}

// MedicalCatalogJSON 医疗扩展目录 JSON 文件内容（SaveDefault 落盘 → --catalog 引用）。
const MedicalCatalogJSON = `[
  {"name":"medgemma-4b-it","family":"medgemma","type":"llm","repo_hf":"google/medgemma-4b-it","params_b":4,"bits":16,"ctx_len":8192,"engine":"vllm","license":"gemma","notes":"医疗多模态；gated 需 HF token 与商用条款确认"},
  {"name":"medgemma-27b-text","family":"medgemma","type":"llm","repo_hf":"google/medgemma-27b-text","params_b":27,"bits":16,"ctx_len":8192,"engine":"vllm","license":"gemma","notes":"27B 文本医疗推理；gated 需 HF token；需 80G 卡或 TP=2"},
  {"name":"bge-medical-embed","family":"bge","type":"embedding","repo_hf":"Blueprint/BGE-medical-zh","params_b":0.3,"bits":16,"ctx_len":512,"engine":"vllm","license":"apache-2.0","notes":"中文医学向量 RAG"},
  {"name":"openmed-pii-deid","family":"openmed","type":"llm","repo_hf":"OpenMed/OpenMed-PII-MedicalNER","params_b":0.4,"bits":16,"ctx_len":4096,"engine":"vllm","license":"apache-2.0","notes":"医疗 PII NER 脱敏；CPU 可跑"},
  {"name":"huatuo-26b","family":"huatuo","type":"llm","repo_hf":"FreedomIntelligence/HuatuoGPT-II-13B","params_b":13,"bits":16,"ctx_len":8192,"engine":"vllm","license":"research-only","notes":"中文医疗对话；gated 商用受限需确认"}
]`

// PII 脱敏接口（F-D7-02 对接位）：OpenMed-PII 是 NER 模型——脱敏流水线把
// 请求 prompt 先经 PII NER 打标再替换。v1 接口面：规则占位（正则脱敏手机号/
// 身份证/住院号），模型对接列 GPU 窗口（CPU 亦可，模型包不在本机）。
// 落点：otelmap F-OB-06 观测合规——prompt/completion 不出域维持，PII 脱敏
// 对采样回流（drift.SampleAndRecord 的 maskPrompt）生效。

// PIIPatterns 规则脱敏正则集合（v1 规则层；模型层对接列窗口）。
// 编译通过性由测试保证。
var PIIPatterns = []string{
	`1[3-9]\d{9}`,                      // 手机号
	`\d{17}[\dXx]`,                     // 身份证
	`(住院|门诊|病历)号[:：]?\s*[A-Za-z0-9-]+`, // 住院/门诊/病历号
	`\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2}`,  // 精确到分的时间戳（就诊时间）
}
