# CommandCode Provider v0.5.0

适配官方 Provider API 的 `CommandCode-Session-Id` 会话标识要求，并将 CLI 模式的请求层、缓存行为与动态模型目录刷新全面对齐 **cmd 1.100.1**。SDK 继续固定在 CPA `v8.0.23`（兼容 CPA `v8.0.23` 至最新 `v8.1.36` 宿主），不修改 CPA 核心。

## 变更

- **Provider API `CommandCode-Session-Id` 与 ZDR**：
  - `/provider/v1/{chat/completions,messages,responses}` 统一发送 `CommandCode-Session-Id`：优先使用 CPA `canonical_session_id` 或 `derived_session_id` + `AuthID` + 选中凭据通过 HMAC-SHA256 派生稳定且凭据隔离的 v4 格式 UUID；任一缺失时回退随机 UUIDv4，避免触发 `400 session_id_required`。
  - 认证前拦截器扩展支持 `CommandCode-Session-Id`、`x-commandcode-session`、`x-deepseek-harness-session-id`、`agent-session-id`（校验可打印 ASCII、≤256 字节，已有 `X-Session-Affinity` 优先）。
  - Provider 模式按配置 `zdr: true` 透传 `x-cmd-zdr: 1`，并新增识别 `premium_credits_exhausted`（400 额度耗尽提升为 402 交由 CPA 冷却切 key）。
- **CLI 模式对齐 `cmd 1.100.1` 端点与请求头指纹**：
  - 推理与配额端点由 `/alpha/*` 迁移至 `/v1/generate`、`/v1/billing/credits`、`/v1/billing/subscriptions`。
  - `/v1/generate` 请求头锁定 `cmd 1.100.1` 精确 17 头（ZDR 18 头）顺序与大小写，新增 `x-cli-surface: cli`，`x-taste-learning` 对齐默认值 `true`（`body.taste` 保持 `null`）；配额接口同步携带 `x-cli-surface: cli`。
  - 更新离线提取脚本与内置兜底快照至 `cmd 1.100.1`（CLI 静态目录 139 项、公开目录 117 项、默认交集 114 项，SHA-256 `b48e2a24f8dfafb24e3c12f7ed3c31f39ac3be958725b5c72bf00045323b66dc`，日期 `2026-12-22`）。
- **CLI 模式动态拉取模型目录（指纹级对齐 `cmd 1.100.1`）**：
  - 匿名请求 `GET <base-url>/provider/v1/models?view=client`，严格对齐官方 Node `fetch`/undici 10 头顺序与小写格式（`user-agent: node`、`if-none-match: "<catalogVersion>"`、`pragma/cache-control: no-cache`、`accept-encoding: br, gzip, deflate`，不携带凭据），支持 `304 Not Modified` 续期与 Brotli/gzip/deflate 8 MiB 有界解压。
  - 动态发布 `hidden != true` 的实时模型集合，隐藏模型仅在显式 `manual-models` 时开放并继承实时能力元数据；失败保留 last-good 并标 `stale`，未拉通时回退内置 114 项交集；同 authority 的 Provider 模式优先复用实时 client 目录能力元数据。
- **CLI 请求体与 Prompt Caching 对齐**：
  - 未传/null/空数组 `system` 时省略 `params.system`（显式 `""` 保留）；结构化 `system` 的 `cache_control` 规范化为原生 `{"type":"ephemeral"}`（仍严格校验输入 `ttl`）。
  - OpenAI Chat/Responses 翻译出的非空 `system` 仅在最后一个非空/非空白 text 块附带 1 个 `{"type":"ephemeral"}`，兼顾前缀缓存并避免 5+ 段 system/developer 触发 Anthropic 4 断点上限（Claude 客户端保持原样）。
  - `params.messages` 严格校验但不再发出非原生 `cache_control`（对齐 `toWireMessages`）；`config.date` 按 `threadId` 稳定保留起始 UTC 日期（跨 UTC 午夜不变，24h 闲置后刷新，上限 4096 条）；`temperature` 保留原始 JSON 数字字面量。

## 已知差异与边界

- 沿用 CPA 宿主 `host.http`：Go TLS ClientHello 不同于 Node/OpenSSL，宿主禁用连接复用，仅发单条 `connection: close`。
- 官方 `toWireSystem` 会向非末尾 system 块追加 `\n`，本插件刻意保持客户端系统提示词原文不变。
- 本地验收均在 loopback 合成上游完成，未调用真实收费端点；上线后建议对同一会话连续多轮请求观测 `cache_read` 增长以确认服务端历史缓存表现。

## 验证与升级

- 本地全量通过：`go mod verify`、`make test`（含 66 项 UI 测试）、`make race`、`make static`（含打包与目录提取测试）、`make build VERSION=0.5.0`。
- 真实宿主集成测试在 **CPA `v8.0.23`** 与 **CPA `v8.1.36`** 两个版本上均全量通过（含 `GET /provider/v1/models?view=client` raw TCP 10 头指纹与 Brotli 解压、`/v1/generate` 17/18 头与缓存字段校验、`CommandCode-Session-Id` 与 ZDR 校验）。
- 发布工作流在 `v0.5.0` tag 上再次执行 `v8.0.23` 门禁，构建并校验 `linux/amd64`、`linux/arm64`、`darwin/arm64` 三个平台包及 `checksums.txt`。
- 升级到 v0.5.0 后按 CPA 提示重载或重启，保留现有配置与凭据。
