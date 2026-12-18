# ai-stack-edge — 院端推理运行时

院端（医院现场）的推理运行时。**只跑推理，不训练**；无 K8s；支持在线/离线双模式；适配多种卡型。

设计文档见项目根目录：
- 《云端院端双层架构-训推一体与推理运行端》— 云端与院端的职责边界
- 《院端运行时设计-双模式与多卡型》— 双模式与卡型适配
- 《院端运行时-五项确认的落地设计》— 域名、U 盘、租户隔离
- 《院端网络环境适配-可外联与不可外联》— 四种网络形态

---

## 已实现（v0.1.0-dev）

| 模块 | 文件 | 说明 |
|---|---|---|
| 配置层 | `internal/config/` | 六个配置文件的解析与校验 |
| 卡型探测 | `internal/detect/` | NVIDIA / 昇腾 / AMD 三厂商探测，分层接口 |
| 卡型匹配 | `internal/profile/` | 卡型 → 引擎参数；显存校验、量化降级、上下文截断 |
| 网络诊断 | `internal/netcheck/` | 四种网络形态的检查，输出人类可读结果与修复命令 |
| CLI | `cmd/ai-stack/` | `doctor` / `detect` / `plan` / `version` |

**代码量**：约 1585 行 Go（含测试），无外部重依赖（仅 `gopkg.in/yaml.v3`）。

---

## 快速开始

### 编译

```bash
# 本机（macOS arm64）
go build -o bin/ai-stack ./cmd/ai-stack

# 交叉编译到测试服务器
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/ai-stack-linux-amd64 ./cmd/ai-stack
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/ai-stack-linux-arm64 ./cmd/ai-stack
```

纯 Go 静态链接，无 CGO 依赖，可直接拷贝运行。

### 部署配置

```bash
sudo mkdir -p /etc/ai-stack
sudo cp configs/*.yaml /etc/ai-stack/
sudo vim /etc/ai-stack/cloud.yaml      # 改 endpoint 与网络形态
sudo vim /etc/ai-stack/identity.yaml   # 填云端签发的 tenant.id
```

### 运行

```bash
# 1. 环境诊断（信息科排障第一站）
sudo ./ai-stack doctor

# 2. 探测本机 GPU 与匹配到的卡型配置
sudo ./ai-stack detect

# 3. 校验模型能否部署，并生成引擎启动参数
sudo ./ai-stack plan --model qwen3-8b --min-vram 18 --quant fp8
```

---

## 诊断输出示例

**隔离形态（通过）**：

```
网络形态: isolated

✓ 网络形态         隔离模式，跳过出站检查
✓ 时间同步         2026-12-15T10:07:29+08:00

诊断通过
```

**代理形态（失败，给出修复命令）**：

```
网络形态: proxy

✓ 代理配置         http=http://proxy.hospital.local:3128 https=http://proxy.hospital.local:3128
✓ 代理排除列表       localhost,127.0.0.1,*.hospital.local
✗ 经代理连通        经代理请求失败: unexpected EOF
    确认代理允许 CONNECT 到云端 443 端口；
    确认代理认证信息正确；
    确认云端域名在代理的白名单内

诊断未通过，请按上述提示修复后重试
```

`--json` 输出结构化结果，便于脚本处理。

---

## 关键设计

### 卡型差异不只是显存

L4 与 RTX 3090 同为 24GB，但量化方式必须不同：

| 卡型 | 架构 | FP8 | 量化 | 上下文上限 |
|---|---|---|---|---|
| L4 | Ada Lovelace | ✅ | fp8 | 32768 |
| RTX 3090 | Ampere | ❌ | int8 | 16384 |

所以每张卡的 `quantization` 必须查 `gpu_profiles.yaml`，不能用公式推算。测试
`TestMatrix_L4vs3090_DifferentQuant` 专门守护这一点。

### 三种校验策略

| 情况 | 处理 | 理由 |
|---|---|---|
| 显存不足 | **拒绝部署** | 带病启动会 OOM，且排障困难 |
| 量化不支持 | **自动降级 + 记录提示** | 降级后仍可用，不应阻断 |
| 上下文超限 | **截断 + 记录提示** | 截断优于拒绝 |

### 代理形态必须按代理路径验证

直连能通**不代表**经代理能通。代理形态下 `doctor` 只做代理路径检查，不做直连测试——
否则会给出误导性的"连通"结论。

### 昇腾路径只留接口

`EngineAdapter` 接口已定义，`mindie` 实现留空。无测试机时不引入 CANN 编译依赖，
避免污染构建链。有测试机后按接口补实现即可。

---

## 配置文件

```
/etc/ai-stack/
├── cloud.yaml           # 云端地址、网络形态（域名唯一来源）
├── mode.yaml            # 业务模式：online / offline
├── gpu_profiles.yaml    # 卡型能力表
├── identity.yaml        # 租户标识（云端签发）
├── overrides.yaml       # 本地高级覆盖（未实现）
├── credentials.json     # 长期凭证
└── certs/
    └── cloud-ca.crt     # 开发期自签 CA
```

六文件职责单一、互不重叠。信息科排障时能快速定位是哪一类配置的问题。

---

## 测试

```bash
go test ./... -cover
```

| 包 | 覆盖率 | 覆盖内容 |
|---|---|---|
| `config` | 42.6% | 配置校验、缺失兜底、形态合法性 |
| `profile` | 29.1% | 显存拒绝、FP8 降级、上下文截断、未登记兜底、卡型矩阵 |
| `detect` | 0% | 依赖真实硬件，需在测试服务器验证 |
| `netcheck` | 0% | 依赖真实网络，需在测试服务器验证 |

`detect` 与 `netcheck` 的单测需要 mock 硬件与网络，建议在测试服务器上做集成验证。

---

## 待实现（按优先级）

| # | 模块 | 说明 | 工作量 |
|---|---|---|---|
| 1 | 离线包导入 | 校验 sha256、解压、按厂商分包导入 | 3 天 |
| 2 | 引擎生命周期 | 拉起容器、健康检查、自动重启、自动回滚 | 4 天 |
| 3 | 轻网关 | API Key 鉴权、限流、转发、Token 计量 | 4 天 |
| 4 | 用量采集 | 本地 SQLite、CSV 导出、在线上报 | 3 天 |
| 5 | 状态页 | 卡型、模式、模型、用量的只读展示 | 3 天 |
| 6 | 安装器 | 前置检查、驱动检测、幂等安装 | 5 天 |
| 7 | ~~中转服务~~ | 已收口（12-16）：前置机 relay 在 **ai-stack-cloud** `internal/relay`（`--relay` 启用 /pime/* 反代 + token 校验 + 模型登记 HotModels，7 测试 + 心跳经 relay 实测）；edge 形态 C 只需 agent `--endpoint` 指向前置机 + `--relay-token`（12-18 已支持 X-Relay-Token 头） | — |

---

## 开发约定

1. **域名不硬编码**。全部从 `cloud.endpoint` 派生。
2. **用量字段白名单**。不在 `include_fields` 的一律不上报。
3. **错误信息要给修复命令**。`doctor` 的输出面向信息科，不是开发者。
4. **配置缺失要兜底**。卡型表缺失用内置表，不阻断启动。
5. **换卡型不改代码**。新增卡型只改 `gpu_profiles.yaml`。
