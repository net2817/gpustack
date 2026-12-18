package catalog

// builtin_seed.go：内置种子条目。
//
// 数据边界：参数量与上下文长度取各模型官方发布口径（Model Card / config.json），
// 均为公开可核验值；院内特有模型（如 Qwen4-35B-A3B-FP8、hymt3-7b）不入种子，
// 由部署侧 catalog.json 登记（备注写来源），避免把不可核验的数字写进代码。
//
// KVBytesPerToken 口径：2 (K+V) × layers × hidden × kv_bits/8；
// 这里登记的是 MHA/标准 GQA 按 hidden 维的保守上限（kv_bits=16）。

var builtinSeed = []Entry{
	{
		Name: "qwen2.5-7b-instruct", Family: "qwen2.5", Type: TypeLLM,
		RepoHF: "Qwen/Qwen2.5-7B-Instruct", RepoMS: "Qwen/Qwen2.5-7B-Instruct",
		ParamsB: 7.6, Bits: 16, CtxLen: 32768, Engine: "vllm",
		License: "Apache-2.0",
		Notes:   "官方 Model Card：7.6B 参数、上下文 32,768",
	},
	{
		Name: "qwen2.5-14b-instruct", Family: "qwen2.5", Type: TypeLLM,
		RepoHF: "Qwen/Qwen2.5-14B-Instruct", RepoMS: "Qwen/Qwen2.5-14B-Instruct",
		ParamsB: 14.8, Bits: 16, CtxLen: 32768, Engine: "vllm",
		License: "Apache-2.0（14B 商用需遵循 Qwen 许可）",
		Notes:   "官方 Model Card：14.8B 参数、上下文 32,768",
	},
	{
		Name: "qwen3-4b", Family: "qwen3", Type: TypeLLM,
		RepoHF: "Qwen/Qwen3-4B", RepoMS: "Qwen/Qwen3-4B",
		ParamsB: 4.0, Bits: 16, CtxLen: 32768, Engine: "vllm",
		License: "Apache-2.0",
		Notes:   "官方 Model Card：4.0B 参数、原生上下文 32,768（YaRN 可扩）",
	},
	{
		Name: "qwen3-embedding-4b", Family: "qwen3-embedding", Type: TypeEmbedding,
		RepoHF: "Qwen/Qwen3-Embedding-4B", RepoMS: "Qwen/Qwen3-Embedding-4B",
		ParamsB: 4.0, Bits: 16, CtxLen: 32768, Engine: "vllm",
		License: "Apache-2.0",
		Notes:   "与院内 A100 9000 端口登记的向量模型同款（Lark LLM部署表）",
	},
	{
		Name: "qwen3-reranker-4b", Family: "qwen3-reranker", Type: TypeReranker,
		RepoHF: "Qwen/Qwen3-Reranker-4B", RepoMS: "Qwen/Qwen3-Reranker-4B",
		ParamsB: 4.0, Bits: 16, CtxLen: 32768, Engine: "vllm",
		License: "Apache-2.0",
		Notes:   "与院内 A100 9001 端口登记的重排模型同款（Lark LLM部署表）",
	},
	{
		Name: "bge-m3", Family: "bge", Type: TypeEmbedding,
		RepoHF: "BAAI/bge-m3", RepoMS: "BAAI/bge-m3",
		ParamsB: 0.57, Bits: 16, CtxLen: 8192, Engine: "vllm",
		License: "MIT",
		Notes:   "XLM-RoBERTa-large 基座（约 568M 参数）、上下文 8,192",
	},
}
