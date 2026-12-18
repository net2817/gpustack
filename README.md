# PRIME 算力平台（璞睿）

自研企业算力平台代码仓库：

- `ai-stack-cloud/` — 云端：模型全生命周期、统一推理网关（四维限流/计费/灰度/LoRA 回注）、认证授权（LDAP/OIDC/RBAC/TLS）、观测（trace/OTLP 引擎关联/告警）、部署（docker/k8s launcher）、发布控制器、评测。28 包 `go test -race` 全绿。
- `ai-stack-edge/` — 院端：医院现场推理运行时（静态单二进制、可离线、双模式、租户隔离）。12 包 `-race` 全绿。

> 品牌演进：历史文档/兼容契约名中出现的 PIME 即本平台（现名 PRIME 璞睿）。
