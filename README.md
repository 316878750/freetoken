# freetoken

免费与付费模型聚合网关：平台管理员在后台接入上游渠道（品牌厂商或第三方中转）并录入平台 key 池，用户注册后用平台生成的 API token（`ft_...`）通过一个 OpenAI 兼容端点（`/v1/chat/completions`）统一调用；平台负责凭据加密托管、模型目录、自动降级、配额、计费与用量记账。

- **默认模式（平台托管）**：普通用户**不能自带上游 key**（`FREETOKEN_ALLOW_BYOK` 默认 `false`），只能创建平台 API token 使用平台池中的模型——0 价免费模型不扣费，付费模型从钱包预扣/结算。自托管或想保留 BYOK 的场景可显式设置 `FREETOKEN_ALLOW_BYOK=true` 重新打开。
- **数据面**：`:8080`，公开，`/v1/*`，用平台 token（`ft_...`）鉴权
- **控制面**：`127.0.0.1:8081`，注册/登录、平台 token、模型广场、钱包、用量 + 内嵌 Web 控制台（管理员另有渠道/模型/定价/用户管理）
- **首发区域**：海外（`FREETOKEN_REGION=global`）
- **许可证**：[AGPL-3.0](LICENSE)

> 当前版本 `0.1.0` 可运行：配置强校验、迁移、注册登录、信封加密密钥库、Top 10 厂商目录种子、`/v1/chat/completions` 流式/非流式、失败冷却与跨厂商降级、用量账本、平台 key 池与钱包计费（含缓存价）、模型广场、管理后台、可选的自定义 OpenAI 兼容端点（默认关闭）、本地 docker-compose、真实上游冒烟脚本。

## 架构

```
 开发者 ── Bearer ft_... ──▶ :8080  /v1/models  /v1/chat/completions
                                      │
                                      ├─ 鉴权（token hash）→ 配额预占（RPM/RPD/TPM）
                                      ├─ 路由：auto / provider/model / model_key
                                      ├─ 候选：BYOK 凭据（仅 FREETOKEN_ALLOW_BYOK=true 时）→ 平台 key 池（platform_servable 模型：0 价免费 / 付费钱包计费）
                                      ├─ 解密凭据（KEK → 用户 DEK / 平台子密钥 → AES-256-GCM）
                                      ├─ 出站防护（域名 allowlist、DNS 校验、禁重定向）
                                      └─ 适配器（openai / gemini）→ 首字节前 429/5xx 冷却换候选
                                      
 浏览器 ── cookie ──▶ 127.0.0.1:8081  /api/* + 内嵌控制台
                         注册登录 · 平台 token · 模型广场 · 钱包/账单 · 用量（BYOK 开关打开时才有 Provider keys）
                         管理员：渠道向导 / 平台 key 池 / 模型 / 分组 / 特殊折扣 / 用户 / 审计
                                      
                     PostgreSQL 17：users / sessions / user_deks / providers /
                     models / credentials / platform_keys / api_tokens /
                     quota_windows / platform_quota_windows / user_platform_windows /
                     usage_events（按月分区）/ payment_events / audit_logs
```

## 快速开始

### 方式一：Docker Compose（推荐）

```bash
cp .env.example .env
# 生成主密钥并填入 .env 的 FREETOKEN_MASTER_KEY
go run ./cmd/freetoken genkey

docker compose up --build
```

启动后：

- 控制台：<http://127.0.0.1:8081>（仅监听本机回环）
- 数据面：`http://localhost:8080/v1`

### 方式二：本地 Go 进程

需要 Go 1.27.5+（已修复标准库 GO-2026-7052）与一个 PostgreSQL 17 实例。

```bash
export FREETOKEN_ENV=development
export FREETOKEN_DATABASE_URL='postgres://freetoken:freetoken_local_dev@127.0.0.1:5432/freetoken?sslmode=disable'
export FREETOKEN_MASTER_KEY="$(go run ./cmd/freetoken genkey)"
export FREETOKEN_COOKIE_SECURE=false

go run ./cmd/freetoken serve     # 启动时自动迁移、建分区、写入目录种子
```

### 方式三：无 Docker 本地开发（Windows 友好）

机器上没有可用的 Docker 时，可以用内置的 `devdb` 启动一个本地 PostgreSQL 18（首次运行会解压约 80 MB 二进制，耗时约 30 秒）：

```bash
# 终端 A：启动数据库（数据保存在用户缓存目录 freetoken/devdb，Ctrl+C 停止）
go run ./cmd/devdb

# 终端 B：启动网关
export FREETOKEN_ENV=development
export FREETOKEN_COOKIE_SECURE=false
export FREETOKEN_DATABASE_URL='postgres://freetoken:freetoken_local_dev@127.0.0.1:5432/freetoken?sslmode=disable'
export FREETOKEN_MASTER_KEY="$(go run ./cmd/freetoken genkey)"   # 想复用同一把主密钥可写进 .env 再 source
# 如果本机直连 Groq / Cerebras 被 Cloudflare 拦截（Test 返回 http_403），让上游请求走本地代理：
# export FREETOKEN_UPSTREAM_PROXY=http://127.0.0.1:7890
go run ./cmd/freetoken serve
```

`devdb` 只监听 `127.0.0.1`，仅用于开发；可用 `-port` 换端口、`-data` 换数据目录、`-verbose` 看数据库日志。

常用子命令：

```bash
freetoken serve                          # 启动服务
freetoken migrate                        # 只执行迁移与分区维护
freetoken seed                           # 只 upsert 内置厂商/模型目录（不覆盖管理员已编辑的行）
freetoken admin create -email a@b.com -password '...'   # 创建/提升管理员
freetoken genkey                         # 生成 base64 32 字节主密钥
freetoken version
```

## 使用流程

1. 打开控制台 <http://127.0.0.1:8081>，注册账号（免费版 `free`：1 个 token；更高档位见 `internal/plans`）。
2. 默认模式下直接进入 **API tokens** 创建平台 token（`ft_` 开头，明文只显示一次，库里只存 SHA-256），然后去 **模型广场 Models** 查看平台池当前提供的模型与折后价格。
3. 用该 token 调用 `/v1`（可选模型来自平台池；免费模型 0 价，付费模型从钱包余额预扣/结算）：

```bash
# 流式，auto 自动选路 + 失败降级
curl -N http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"Hello"}]}'

# 指定厂商/模型（provider/model_key）
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"groq/llama-3.3-70b-versatile","messages":[{"role":"user","content":"Hello"}]}'

# 查看当前账号可用模型
curl http://localhost:8080/v1/models -H "Authorization: Bearer ft_..."
```

> 自托管/开发场景如需允许用户自带厂商 key：设置 `FREETOKEN_ALLOW_BYOK=true`，控制台会重新出现 **Provider keys** 页面，BYOK 凭据优先于平台池；详见下文“用户 BYOK 开关”。

响应头会带上 `X-Request-Id`、`X-Provider`、`X-Model`、`X-Fallback-Count`、`X-Route-Source`，便于排查实际命中的厂商、降级次数与路由来源。

## 真实上游冒烟（Groq / Cerebras / OpenRouter）

`cmd/smoke` 会对运行中的实例完成一遍真实链路：注册账号 → 存入环境变量里的厂商 Key → 创建平台 token → 对每家厂商各发一次流式请求 → 再发一次 `auto` 验证选路与降级，并打印首 token 延迟、总耗时、命中厂商与回复内容。

```bash
# 先启动服务（docker compose up -d 或 go run ./cmd/freetoken serve）
GROQ_API_KEY=gsk_... \
CEREBRAS_API_KEY=csk-... \
OPENROUTER_API_KEY=sk-or-... \
./scripts/smoke.sh
```

- 三个变量可以只设置其中一部分，未设置的厂商会被跳过。
- 可用参数：`-console`、`-api`、`-email`、`-password`（默认每次注册一个 `smoke<时间戳>@example.com` 的一次性账号）。

## 第三方 / 自建 OpenAI 兼容端点（默认关闭）

设置 `FREETOKEN_ALLOW_CUSTOM_PROVIDERS=true` **且** `FREETOKEN_ALLOW_BYOK=true` 后，用户可以在控制台 **Provider keys** 里选择 **Custom (OpenAI-compatible) — 第三方 / 自建**，填写名称、HTTPS base URL、API key 和模型列表（可点 **Fetch models** 自动请求 `GET {base_url}/models` 拉取，留空保存时也会自动拉取）：

- 数据模型：每个端点一行 `user_endpoints`（`base_url`、`models` JSONB，按 `user_id` 隔离）；API key 仍是 `credentials` 表里的信封加密密文（`provider_id='custom'`，`endpoint_id` 外键指向端点，删除端点会级联删除凭据）。
- 路由：模型 ID 为 `custom:<endpoint-id>/<model>`，`/v1/models` 只列出当前用户自己的端点模型；`auto` 会优先走官方免费厂商，官方不可用时才回退到自定义端点。
- 安全约束：生产环境只允许 HTTPS（仅开发环境开启 `FREETOKEN_ALLOW_PRIVATE_EGRESS` 时允许 http，便于本地 mock）；base URL 不允许内嵌账号密码、query 或 fragment；出站请求只发往该端点登记的主机，沿用 egress 的私网/回环/云元数据 IP 拦截与禁止重定向；`Test`、`Fetch models` 和真实请求走同一条受保护链路；端点与凭据对其他用户不可见（跨用户访问返回 404）；自定义端点同样占用套餐凭据额度。
- 关闭开关时：控制台不显示该选项，创建/发现/测试接口返回 403 `custom_providers_disabled`，已存在的自定义端点不再出现在 `/v1/models`，也不会被路由。
- 风险提示：第三方中转或自建网关能看到明文 key 和全部请求/响应内容；免费层 ToS 通常禁止转手或代理。界面会明确标注“第三方/自建”，请只添加你信任的服务。

## 用户 BYOK 开关（默认关闭）

平台默认不允许普通用户自带厂商 key：`FREETOKEN_ALLOW_BYOK=false`（默认）时，用户只能创建平台 token（`POST /api/tokens` 生成 `ft_...`）并使用平台 key 池提供的 `platform_servable` 模型（0 价免费 / 付费钱包结算）。

- 后端：`Gateway.SetBYOKEnabled` 关闭时忽略所有非自定义端点的用户凭据（即使库里已存在旧 BYOK 凭据也不参与路由），自定义端点也不参与路由；`/api/me`、`/api/summary` 的 `features.byok` 为 `false`；`POST /api/credentials`、`POST /api/endpoints`、`POST /api/endpoints/discover`、`POST /api/endpoints/{id}/test` 返回 403 `byok_disabled`；`/v1/models` 与 `/api/square` 不再输出 `byok` 来源，已存在的自定义端点也不在 `/v1/models` 列出（`GET /api/endpoints` 返回 `enabled:false`）。自定义端点还额外受 `FREETOKEN_ALLOW_CUSTOM_PROVIDERS` 控制。
- 控制台：侧栏隐藏 **Provider keys** 导航，Overview/模型广场/账单文案改为平台模式，引导用户到 **API tokens** 生成 `ft_...`。
- 自托管或需要保留 BYOK 的场景：设置 `FREETOKEN_ALLOW_BYOK=true` 即可恢复原有 BYOK 优先逻辑（e2e 测试环境也显式打开以覆盖该路径）。
- 说明：`plans.Credentials` 仍保留为 BYOK 凭据上限，仅在开关打开时生效。

## 计费、钱包与模型广场（阶段 C）

平台对 **平台 key 池（platform）中的 `platform_servable` 模型** 计费：四个价格全为 0 的免费模型不碰钱包；有任一非零价格的模型按实际用量从钱包预扣并结算。BYOK（仅 `FREETOKEN_ALLOW_BYOK=true` 时）与自定义端点完全不碰钱包。

- **平台池资格解耦（迁移 0007）**：`models.platform_servable`（默认 `true`）单独控制模型能否走平台 key 池并被计费售卖，与 `is_free`（仅“免费层/展示”语义，用于模型广场标记）相互独立。管理员可在 **模型管理 Models** 的编辑表单里勾选/取消 **Platform-pool servable**，表格 **Tags** 列显示 `free`/`paid` 与 `pool`/`no pool`。因此第三方付费模型（`is_free=false` + `platform_servable=true` + 非零价格）可以通过平台池售卖并走钱包结算；也可把免费模型设为 `platform_servable=false` 使其不进平台池（`/v1/models`、`/api/square` 不出现，调用返回 400 `no_candidates`）。

- **定价与折扣**：模型有四个原价字段：`price_input_micro` / `price_output_micro` / `price_cache_read_micro` / `price_cache_write_micro`（单位：微元 / 百万 tokens，1 元 = 1,000,000 微元；全为 0 表示不计费）。缓存价 `0` 表示“不单独设缓存价”，缓存 token 回退按输入价计费。折扣统一用倍率 `discount_bps`（1..10000，10000 = 1.0000 原价，8000 = 0.80）。解析优先级（命中即停，不叠乘）：**特殊折扣（用户 × 模型，未过期）> 分组折扣（分组启用）> 模型折扣 > 10000 原价**。实际费用 `cost = ceil((uncached×pin + cacheRead×pcacheRead + cacheWrite×pcacheWrite + out×pout) × bps / 10^10)` 微元，其中 `uncached = in − cacheRead − cacheWrite`（缓存 token 是输入 token 的子集，折扣作用于整个小计）。
- **缓存 token 计量**：适配器把各协议的 prompt-cache 字段归一到 `upstream.Usage.CacheReadTokens` / `CacheWriteTokens`：OpenAI 兼容协议读 `usage.prompt_tokens_details.cached_tokens`（流式与一次性响应都解析；兼容 `prompt_cache_hit_tokens`），Gemini 读 `usageMetadata.cachedContentTokenCount` 并在转发的 OpenAI 形状 `usage` 里补回 `prompt_tokens_details.cached_tokens`；Anthropic 的 `cache_read_input_tokens` / `cache_creation_input_tokens` 待接入该协议适配器时沿用同一对字段。`usage_events` 记录 `cache_read_tokens` / `cache_write_tokens` 及价格快照 `cache_read_price_micro` / `cache_write_price_micro`。
- **预扣与结算**：付费平台请求在转发前按“提示词估算 + max_tokens（默认 1024）”预扣一笔 `hold`（`HoldWallet` 条件扣减，余额不足返回 **402 `insufficient_balance`**）；请求结束后按实际 token 结算（`SettleWallet`，多退少补，余额可为负并写 `consume` 流水、累加 `total_spent_micro`）；上游失败或客户端断开且没有 usage 时全额退回（`ReleaseHold`）；进程崩溃遗留超过 15 分钟的 hold 在启动时回收。
- **注册赠送**：`FREETOKEN_SIGNUP_BONUS_MICRO`（默认 0，允许 0–1,000,000,000,000 微元，即最高 ¥1,000,000）开启后，新注册用户自动建钱包并写入 `signup_bonus` 流水。
- **用户侧 API**：`GET /api/square`（模型广场：启用模型 + 分组、原价/折后价含缓存价、折扣来源、可用来源 `platform`/`byok`、余额状态 `ok`/`insufficient`/`free`、平台配额）；`GET /api/wallet`（钱包汇总 + 最近 100 条流水）；`GET /api/summary` 增加 `wallet` 块；`/api/usage` 事件含 `cost_micro`、折扣与价格快照、`cache_read_tokens` / `cache_write_tokens`。
- **控制台页面**：
  - **OVERVIEW** 增加钱包卡片（余额 / 今日消费 / 累计消费 / 累计充值）。
  - **模型广场 Models**：按分组标签与关键词筛选；显示每百万 tokens 折后价与划掉的原价、缓存读取/写入折后价（未单独设价显示 `cache = input`）、折扣倍率与来源、可用来源徽标；付费模型余额不足时提示 **insufficient balance** 并提供“Top up”跳转。
  - **账单 Billing**：余额、今日消费、累计消费、累计充值四张卡片 + 钱包流水表（类型、金额、变动后余额、备注/模型/请求）。
  - **Usage** 表格增加 **Cache hit** 与 **Cost** 列（`¥x.xxxxxx` 格式，微元精确展示）。
- **管理员页面（阶段 C 新增）**：
  - **模型管理 Models**：表单与表格新增模型分组、输入/输出原价与缓存读取/写入原价（按“元 / 百万 tokens”填写，前端换算为微元）、模型折扣（按倍率填写，如 `0.80`），并可按分组筛选；表格额外显示缓存价行（未设价显示 `cache = input`）。
  - **模型分组 Groups**：分组 CRUD（名称、描述、分组折扣倍率、排序、启停）；删除分组后其模型变为未分组并回退到模型级折扣。
  - **特殊折扣 Discounts**：为“用户 × 模型”设置覆盖折扣（倍率、备注、过期时间可选，重复保存同一组合即覆盖）；列表显示用户邮箱、模型、过期状态，可移除。
  - **用户管理 Users**：按邮箱/昵称、状态、套餐筛选；查看单个用户详情（钱包、流水最近 50 条、近 30 天用量与事件、凭据数）；修改套餐/状态/角色；钱包充值（`recharge`）或调整（`adjust`，可为负但余额不得低于 0）。内置守卫：不能封禁/降级自己（`self_guard`），至少保留一名 active 管理员（`last_admin`）。
- 相关管理 API 均位于 `/api/admin/*` 并写审计（`admin.group.*`、`admin.discount.*`、`admin.user.*`）；金额上限 ±¥1,000,000、价格上限 ¥100,000 / 百万 tokens（四个价格字段同限）、`discount_bps` 1..10000。

## 管理后台（管理员）

用 CLI 创建或提升管理员账号（`role=admin`），然后用该账号登录控制台即可看到侧栏 **ADMIN** 分组：

```bash
freetoken admin create -email admin@example.com -password 'a-strong-passphrase'
```

当前已实现（阶段 A + B + C）：

- **渠道管理 Channels**：新建/编辑上游厂商（`id`、名称、协议 openai/anthropic/gemini、HTTPS base URL、docs/ToS 链接、ToS 状态、免费额度说明、启停）；保存后即时刷新出站域名白名单，新渠道立刻可被路由；禁用厂商立即从 `/v1/models` 与候选中移除。
  - **新建渠道向导（3 步）**：① 填渠道信息与 API 地址 → `POST /api/admin/providers` 建渠道；② 录入平台 key（`POST /api/admin/providers/{id}/keys`，ToS forbidden 会被拒绝）；③ 点 **Fetch models from /models** 拉取上游模型（使用已保存的平台 key），勾选列表或直接在 **Manual model ids** 文本框手填（一行一个或逗号分隔），设置优先级/输入输出价/`is_free`/`platform_servable` 后批量创建模型。即使拉取失败也可只靠手工模型 id 完成接入。已有渠道仍可在下方 **Platform keys** 与 **Fetch models from upstream** 卡片中管理 key 与补拉模型。
- **平台 key 池 Platform keys**：管理员为厂商录入平台持有的上游 key（独立加密域存储，界面只显示 `••••` 尾号）。用户没有某厂商的个人 key（或个人 key 触发限流）时，免费模型自动回落到平台池：`BYOK 永远优先 → 平台 key 轮询（最久未用优先）→ 失败冷却后切换`。平台流量同时受三层配额约束——key 自身按模型计的 RPM/RPD/TPM/TPD、用户套餐的平台配额（与个人 key 配额分开计）、以及 ToS 状态为 `forbidden` 的厂商拒绝入池。支持逐个 key 的探活（Test）、启停、改名与吊销；坏 key 会被自动标记 `invalid` 并剔除出轮询，池内剩余 key 继续服务。Overview 显示用户当日平台池用量；Usage 页每条请求标注 `byok` / `platform` 来源（响应头 `X-Route-Source`）。开关 `FREETOKEN_PLATFORM_POOL_ENABLED`（默认开启）可整体停用。
- **模型管理 Models**：模型广场的数据源；按厂商/分组/关键词筛选，新增/编辑模型的显示名、能力（chat/tools/vision/embedding）、上下文、优先级、上游配额（RPM/RPD/TPM/TPD）、是否免费、**平台池可服务（Platform-pool servable）**、启停、定价与折扣、所属分组（见上一节）；`Fetch models from upstream` 可用临时 key 或已登记的平台 key 拉取上游 `/models` 并逐个加入。
- **模型分组 Groups / 特殊折扣 Discounts / 用户管理 Users**：见上一节“计费、钱包与模型广场（阶段 C）”。
- **审计日志 Audit**：最近 100 条管理员操作（`admin.provider.*` / `admin.model.*` / `admin.group.*` / `admin.discount.*` / `admin.user.*` 等）。
- **种子不覆盖管理员编辑**：`providers` / `models` 新增 `origin` 与 `admin_locked`；管理员改过或新建的行在启动 seed 时保持原样，未改动的内置行仍随代码更新。
- 管理 API 全部位于控制面 `/api/admin/*`，需要 `role=admin` 会话（非管理员返回 403 `admin_required`），所有变更写入 `audit_logs`。

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `FREETOKEN_ENV` | `production` | `development` / `production` |
| `FREETOKEN_ADDR` | `:8080` | 数据面监听地址 |
| `FREETOKEN_CONSOLE_ADDR` | `127.0.0.1:8081` | 控制面监听地址；生产环境非回环必须显式 `FREETOKEN_CONSOLE_EXPOSE=true` |
| `FREETOKEN_CONSOLE_EXPOSE` | `false` | 确认控制面由内网/反向代理保护 |
| `FREETOKEN_DATABASE_URL` | 必填 | 仅支持 `postgres://` / `postgresql://` |
| `FREETOKEN_MASTER_KEY` | 必填 | base64 32 字节，`freetoken genkey` 生成；全零会被拒绝 |
| `FREETOKEN_COOKIE_SECURE` | 生产 `true` | 生产环境为 `false` 会启动失败 |
| `FREETOKEN_ALLOWED_ORIGINS` | 空 | 控制面额外允许的 Origin（逗号分隔） |
| `FREETOKEN_REGION` | `global` | `global` / `cn`；首发仅 `global` |
| `FREETOKEN_SESSION_TTL` | `168h` | 会话有效期，范围 1h–2160h |
| `FREETOKEN_UPSTREAM_TIMEOUT` | `90s` | 上游请求超时，范围 5s–10m |
| `FREETOKEN_MAX_BODY_BYTES` | `1048576` | `/v1` 请求体上限 |
| `FREETOKEN_SEED_CATALOG` | `true` | 启动时 upsert 内置目录 |
| `FREETOKEN_ALLOW_PRIVATE_EGRESS` | `false` | 仅开发环境可开启，生产环境开启会启动失败 |
| `FREETOKEN_ALLOW_CUSTOM_PROVIDERS` | `false` | 是否允许用户添加自定义 OpenAI 兼容端点（第三方中转/自建网关），见下文；需要同时打开 `FREETOKEN_ALLOW_BYOK` |
| `FREETOKEN_ALLOW_BYOK` | `false` | 是否允许用户自带上游厂商 key（BYOK）。默认关闭：普通用户不能添加 Provider keys / 自定义端点（`POST /api/credentials`、`/api/endpoints` 返回 403 `byok_disabled`，控制台隐藏 Provider keys 入口，`/v1/models`、`/api/square` 不出现 `byok` 来源），只能创建平台 token 使用平台池；设为 `true` 恢复 BYOK 优先路由 |
| `FREETOKEN_PLATFORM_POOL_ENABLED` | `true` | 是否启用平台 key 池（`platform_servable` 模型由平台 key 提供服务），见"管理后台" |
| `FREETOKEN_SIGNUP_BONUS_MICRO` | `0` | 新用户注册赠送的钱包金额（微元，1 元 = 1,000,000；范围 0–1,000,000,000,000，即最高 ¥1,000,000）；0 表示不赠送 |
| `FREETOKEN_UPSTREAM_PROXY` | 空 | 上游调用走指定代理（`http://`、`https://`、`socks5://`、`socks5h://`）。用于本机或机房无法直连 Groq/Cerebras 等厂商的网络；设置后目标域名解析与 IP 校验由代理完成，厂商域名 allowlist、HTTPS 与禁重定向仍然生效 |
| `FREETOKEN_TRUST_PROXY` | `false` | 是否信任 `X-Forwarded-For` |
| `FREETOKEN_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |

## 目录结构

```
cmd/freetoken/          单二进制入口：serve / migrate / seed / admin / genkey
cmd/devdb/              无 Docker 本地开发用的 PostgreSQL 18 启动器
cmd/smoke/              真实上游冒烟工具（Groq / Cerebras / OpenRouter）
internal/config/        环境变量加载与强校验
internal/db/            pgx 连接、内嵌 SQL 迁移、用量分区维护
internal/store/         所有 SQL 访问（用户/会话/凭据/token/配额/用量/审计/分组/定价/钱包）
internal/vault/         KEK → 用户 DEK → 凭据 AES-256-GCM 信封加密
internal/auth/          argon2id 口令、邮箱与密码校验、token 生成与哈希
internal/catalog/       厂商/模型类型 + Top 10 种子（37 个模型）
internal/upstream/      openai / gemini 协议适配器（SSE 归一化）
internal/gateway/       候选路由、配额预占、冷却、失败分类与降级、探活、计费预扣与结算
internal/egress/        出站防护：域名 allowlist、DNS→IP 校验、禁重定向
internal/httpapi/       数据面 /v1（Bearer ft_ 鉴权、SSE 透传、记账）
internal/console/       控制面 /api + 内嵌控制台静态资源（含模型广场 / 账单 / 管理后台接口）
internal/plans/         套餐限额（free / plus / pro / team）
internal/ratelimit/     固定窗口限流（登录、注册）
migrations/             内嵌 SQL 迁移（embed.FS）
web/                    内嵌控制台（web/dist/index.html）
scripts/smoke.sh        冒烟脚本入口
docs/                   选型安全审计报告、技术方案 v1
```

## 安全设计要点

- **凭据加密**：`FREETOKEN_MASTER_KEY`（KEK）只存在环境变量；每个用户独立 DEK，由 KEK 包装后入库；凭据密钥从 DEK 域分离派生，AAD 绑定 `userID|credentialID|providerID`，密文搬移到其他用户/厂商无法解密。
- **口令与会话**：argon2id（m=65536, t=1, p=4）+ 弱口令黑名单；未知账号登录也执行一次哈希以均衡耗时；会话 token 只存 SHA-256，Cookie 为 `HttpOnly + Secure + SameSite=Lax`。
- **CSRF**：控制面所有写操作要求 `X-Requested-With: freetoken`，并校验 `Origin` 与 Host/允许列表一致。
- **SSRF 防护**：出站仅允许目录中厂商域名；自定义 `DialContext` 在 DNS 解析后校验 IP，拒绝回环、私网、链路本地、云元数据、CGNAT、NAT64/6to4 映射地址；禁止跟随重定向。
- **降级边界**：仅在首字节返回前对 429/5xx/超时重试下一个候选；401/403 标记凭据 `invalid`；流式响应一旦开始输出不再重试。
- **多租户隔离**：所有凭据/令牌/用量查询都带 `user_id` 条件；跨用户访问返回 404。
- **配置强校验**：生产环境禁止非回环控制面、禁止 `FREETOKEN_COOKIE_SECURE=false`、禁止私网出站、拒绝非 Postgres 连接串与弱/全零主密钥。

## 测试

```bash
go test ./... -timeout 8m
```

- 纯单元测试：`config`、`vault`、`auth`、`upstream`、`egress`
- 端到端测试（`internal/e2e`）：使用 `embedded-postgres` 拉起真实 PostgreSQL 18 + `httptest` 模拟上游，覆盖注册/登录/CSRF、凭据加密与租户隔离、套餐限制、流式与非流式、429 降级与冷却、凭据标 invalid、token 吊销、用量账本；阶段 C 追加 `TestStorePricingBilling`（分组/折扣覆盖链/费用算术含缓存价与回退/`hold-settle-退款-过期回收`/用户管理）、`TestBillingPlatformModel`（模型广场、预扣与 402、缓存 token 结算快照、失败释放、注册赠送）、`TestAdminBilling`（分组/折扣/用户管理 API、自封与最后管理员守卫、钱包充值调整、缓存价 PATCH 校验、审计）、`TestPlatformServableDecoupled`（付费第三方模型 `is_free=false` + `platform_servable=true` 走平台池并被钱包结算、`platform_servable=false` 不可见/400 `no_candidates`、管理员 PATCH 切换持久化）、`TestBYOKDisabledByDefault`（BYOK 关闭时 403 `byok_disabled`、`features.byok=false`、旧 BYOK 凭据不参与路由、仅平台池可用）。
- 首次运行 e2e 需要下载嵌入式 PostgreSQL 二进制，耗时约 1 分钟。

## 已知限制与路线图

- 目录里的免费额度（RPM/RPD/TPM/TPD）是快照数据，需要定期复核；目前无后台自动刷新。
- 目前仅实现 `openai` 与 `gemini` 协议适配器；`anthropic` 协议、`/v1/embeddings`、`/v1/models` 的完整 OpenAI 兼容字段尚未实现。
- 自定义端点仅支持 OpenAI 兼容协议（`/chat/completions` 与 `/models`），不支持自定义请求头、模型名映射或按端点限流。
- 支付/套餐升级（`payment_events` 表已建）尚未接入。
- 管理后台已提供 Web 界面（渠道 / 平台 key / 模型 / 模型分组 / 特殊折扣 / 用户管理 / 审计）；计费已支持预扣结算与钱包流水，但**在线支付/套餐自助升级**尚未接入（`payment_events` 表已建，目前由管理员手工充值）。
- 中国区（`cn`）未开放，按计划首发只做海外区。

## 许可证

本项目以 [GNU Affero General Public License v3.0](LICENSE)（AGPL-3.0）发布，完整条款见根目录 [LICENSE](LICENSE) 文件。

- 你可以自由使用、修改和分发本软件，包括商用。
- 分发修改版，或修改后通过网络向用户提供服务时，必须按 AGPL-3.0 第 13 条向这些用户提供完整的对应源码（含你的修改），并保留原有版权与许可声明。
- 本软件按“现状”提供，不附带任何明示或暗示的担保。

## 更多背景

更多背景见 [docs/开源Token聚合平台选型与安全审计.md](docs/开源Token聚合平台选型与安全审计.md) 与 [docs/BYOK聚合平台-技术方案-v1.md](docs/BYOK聚合平台-技术方案-v1.md)。
