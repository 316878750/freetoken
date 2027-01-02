# freetoken

[English](README.en.md) | 简体中文

免费与付费模型聚合网关：平台管理员在后台接入上游渠道（品牌厂商或第三方中转）并录入上游 API Key 池，用户注册后用平台生成的 API Key（`ft_...`）通过一个 OpenAI 兼容端点（`/v1/chat/completions`）统一调用；平台负责上游 key 加密托管、模型目录、自动降级、配额、计费与用量记账。

- **唯一供给模式（平台托管）**：用户**不持有任何上游厂商 key**，只能创建平台 API Key 使用上游 API Key 池中的模型——0 价免费模型不扣费，付费模型从钱包预扣/结算。渠道管理的本质就是接入上游大模型资源（渠道 + 上游 API Key + 模型）。
- **数据面**：`:8080`，公开，`/v1/*`，用平台 API Key（`ft_...`）鉴权
- **控制面**：`127.0.0.1:8081`，注册/登录、API Keys、模型广场、钱包、用量 + 内嵌 Web 控制台（管理员另有渠道/模型/定价/用户管理）
- **区域**：支持 `global`（海外，默认）与 `cn`（中国区）两个区域标识（`FREETOKEN_REGION`）；两者仅作为用户/站点区域属性写入，功能本身不做区域裁剪
- **许可证**：[AGPL-3.0](LICENSE)

> 当前版本 `0.1.0` 可运行：配置强校验、迁移、注册登录、上游 API Key 信封加密托管、Top 10 厂商目录种子、`/v1/chat/completions` 流式/非流式、失败冷却与跨厂商降级、用量账本、上游 API Key 池与钱包计费（含缓存价）、模型广场、管理后台、本地 docker-compose、真实上游冒烟脚本。

## 架构

```
 开发者 ── Bearer ft_... ──▶ :8080  /v1/models  /v1/chat/completions  /v1/embeddings
                                      │
                                      ├─ 鉴权（token hash）→ 配额预占（RPM/RPD/TPM）
                                      ├─ 路由：auto / 对外模型 ID(public_id) / provider/model_id / model_id
                                      ├─ 候选：上游 API Key 池（有可用上游 API Key 的渠道 + 启用模型：0 价免费 / 付费钱包计费）
                                      ├─ 解密上游 API Key（KEK → 平台子密钥 → AES-256-GCM）
                                      ├─ 出站防护（域名 allowlist、DNS 校验、禁重定向）
                                      └─ 适配器（openai / anthropic / gemini）→ 首字节前 429/5xx 冷却换候选
                                      
 浏览器 ── cookie ──▶ 127.0.0.1:8081  /api/* + 内嵌控制台
                         注册登录 · API Keys · 模型广场 · 钱包/账单 · 用量
                         管理员：渠道向导 / 上游 API Key 池 / 模型 / 分组 / 特殊折扣 / 用户 / 审计
                                      
                     PostgreSQL 17：users / sessions / providers / models /
                     upstream_api_keys / api_tokens / upstream_api_key_quota_windows /
                     user_platform_windows / usage_events（按月分区）/
                     wallet_holds / payment_events / audit_logs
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

1. 打开控制台 <http://127.0.0.1:8081>，注册账号（默认 `free` 套餐；各档位的平台调用配额见 `internal/plans`，API Key 数量不设上限）。
2. 进入 **API Keys** 创建 API Key（`ft_` 开头，明文只显示一次，库里只存 SHA-256），然后去 **模型广场 Models** 查看平台当前提供的模型与折后价格。
3. 用该 token 调用 `/v1`（可选模型来自平台池；免费模型 0 价，付费模型从钱包余额预扣/结算）：

```bash
# 流式，auto 自动选路 + 失败降级
curl -N http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"Hello"}]}'

# 按对外模型 ID 调用（管理员设置的 public_id，别名；多渠道同名时按优先级自动降级）
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"Hello"}]}'

# 指定厂商/模型（provider/model_id，始终可用）
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"groq/llama-3.3-70b-versatile","messages":[{"role":"user","content":"Hello"}]}'

# 查看当前账号可用模型
curl http://localhost:8080/v1/models -H "Authorization: Bearer ft_..."
```

响应头会带上 `X-Request-Id`、`X-Provider`、`X-Model`、`X-Fallback-Count`，便于排查实际命中的厂商与降级次数。

## 术语说明（Model ID 与上游 API Key）

- **Model ID**：上游模型的名字（例如 `llama-3.3-70b-versatile`、`kimi-k3.1-pro`），对应 `models.model_id` 列与管理接口 JSON 字段 `model_id`（迁移 `0010` 由 `model_key` 重命名而来），控制台界面统一显示为 **Model ID**。它**不是密钥**，只是发给上游请求体里的 `model` 值。
- **上游 API Key**：上游厂商签发的真实密钥（`gsk_...`、`sk-...`），在「渠道管理 → 上游 API Keys」里录入，加密存储（表 `upstream_api_keys`，迁移 `0010` 由 `platform_keys` 重命名而来），界面只显示尾号，用于上游请求头 `Authorization: Bearer <上游 API Key>`。
- **内部自增主键**：指向 `models.id` 的数字引用在库和接口里统一叫 `catalog_model_id`（迁移 `0010` 由原 `model_id` 重命名，避免与字符串型的 Model ID 重名）。
- 两者关系：一个渠道（provider）可以录入多把上游 API Key 轮询使用；该渠道下每个模型有自己的 Model ID；上游配额按「上游 API Key × Model ID」计数。

## 对外模型 ID（public_id / 模型别名）

`models.public_id`（迁移 `0009`）是**面向调用方的模型 ID**，由管理员在“模型管理 Models”里设置（可选，最长 128 字符，不能含空白/控制字符，`auto` 为保留字）：

- **暴露**：设置了 `public_id` 的模型在 `GET /v1/models` 中以别名出现（`owned_by: "freetoken"`），多个渠道共用同一别名时只出现一次；未设置的仍以 `provider/model_id` 出现。
- **解析顺序**（`/v1/chat/completions` 的 `model` 字段）：`auto`（全部启用模型，按目录顺序）→ 精确的 `provider/model_id`（即使该模型有别名也仍可单独指定某条渠道）→ 精确的 `public_id`（同别名的所有启用模型）→ 裸 Model ID（跨渠道同上游模型）。
- **同别名多渠道降级**：同一 `public_id` 下的模型按 `priority` 升序（小者优先）→ `provider_id` → Model ID 依次尝试，遇 429/5xx/404/无效 key 自动切到下一个候选，`X-Fallback-Count` 记录切换次数；每个候选按各自的价格/折扣/上游 API Key 计费结算。
- **上游 Model ID 不变**：发给上游的 Model ID（即模型管理里的 Model ID，上游请求体的 `model` 字段）不会被别名改写；别名只影响对外名称与路由分组。
- **模型广场**：`GET /api/square` **只发布设置了 `public_id` 的模型**，且只返回面向调用方的字段：`id`、`call_id`（= `public_id`，传给 `model` 的 ID）、`display_name`、`public_id`、`group_id`/`group_name`、`effective`（原价/折后价/折扣倍率/折扣来源/是否免费）、`balance_state`。渠道、上游 Model ID、`provider/model_id`、能力、上下文等上游路由信息一律不返回；控制台模型广场只显示三列：**模型名称、价格（每百万 tokens）、折扣**。未设置 `public_id` 的模型仍可被 `provider/model_id` 调用，但不会出现在模型广场。
- **校验**：`POST /api/admin/models` 与 `PATCH /api/admin/models/{id}` 接受 `public_id`（PATCH 传空串即清除别名）；非法值返回 `400 invalid_public_id`；创建/更新写审计（`public_id` 字段）。

## 真实上游冒烟（Groq / Cerebras / OpenRouter）

`cmd/smoke` 会对运行中的实例完成一遍真实链路：注册一次性账号 → 创建 API Key → 通过 `/v1/models` 读取上游 API Key 池当前暴露的模型 → 对每家厂商各发一次流式请求 → 再发一次 `auto` 验证选路与降级，并打印首 token 延迟、总耗时、命中厂商与回复内容。上游 key 必须已由管理员在渠道管理里录入上游 API Key 池；smoke 账号本身不持有任何上游凭据。

```bash
# 先启动服务并让管理员接入渠道与上游 API Key（docker compose up -d 或 go run ./cmd/freetoken serve）
./scripts/smoke.sh
```

- 模型池里没有任何可用模型时脚本会提示先让管理员添加上游 API Key。
- 可用参数：`-console`、`-api`、`-email`、`-password`（默认每次注册一个 `smoke<时间戳>@example.com` 的一次性账号）。

## 计费、钱包与模型广场（阶段 C）

平台对 **上游 API Key 池中的模型** 计费：四个价格全为 0 的免费模型不碰钱包；有任一非零价格的模型按实际用量从钱包预扣并结算。平台上的所有模型都由管理员接入上游渠道，不存在用户自带 key 的路径。

- **平台资格**：一个模型可被平台路由/售卖的条件 = 模型启用 + 所属渠道启用 + 渠道至少有一个可用上游 API Key（未吊销、启用、状态不是 `invalid`/`disabled`）+ 用户套餐允许平台调用（`PlatformAllowed()`）。`is_free` 仅作为“免费层/展示”语义用于模型广场标记；是否收费只看四个价格是否全为 0（`Pricing.Free()`）。管理员停用模型或渠道、或吊销最后一个上游 API Key 后，该模型从 `/v1/models`、`/api/square` 消失，调用返回 404 / 400 `no_candidates`。

- **定价与折扣**：模型有四个原价字段：`price_input_micro` / `price_output_micro` / `price_cache_read_micro` / `price_cache_write_micro`（单位：微美元 / 百万 tokens，1 美元 = 1,000,000 微美元；全为 0 表示不计费）。缓存价 `0` 表示“不单独设缓存价”，缓存 token 回退按输入价计费。折扣统一用倍率 `discount_bps`（1..10000，10000 = 1.0000 原价，8000 = 0.80）。解析优先级（命中即停，不叠乘）：**特殊折扣（用户 × 模型，未过期）> 分组折扣（分组启用）> 模型折扣 > 10000 原价**。实际费用 `cost = ceil((uncached×pin + cacheRead×pcacheRead + cacheWrite×pcacheWrite + out×pout) × bps / 10^10)` 微美元，其中 `uncached = in − cacheRead − cacheWrite`（缓存 token 是输入 token 的子集，折扣作用于整个小计）。
- **缓存 token 计量**：适配器把各协议的 prompt-cache 字段归一到 `upstream.Usage.CacheReadTokens` / `CacheWriteTokens`：OpenAI 兼容协议读 `usage.prompt_tokens_details.cached_tokens`（流式与一次性响应都解析；兼容 `prompt_cache_hit_tokens`），Gemini 读 `usageMetadata.cachedContentTokenCount` 并在转发的 OpenAI 形状 `usage` 里补回 `prompt_tokens_details.cached_tokens`；Anthropic 适配器把 `cache_read_input_tokens` / `cache_creation_input_tokens` 归一为同一对缓存字段，并按 `input_tokens + 缓存读写` 还原总提示词 token。`usage_events` 记录 `cache_read_tokens` / `cache_write_tokens` 及价格快照 `cache_read_price_micro` / `cache_write_price_micro`。
- **预扣与结算**：付费平台请求在转发前按“提示词估算 + max_tokens（默认 1024）”预扣一笔 `hold`（`HoldWallet` 条件扣减，余额不足返回 **402 `insufficient_balance`**）；请求结束后按实际 token 结算（`SettleWallet`，多退少补，余额可为负并写 `consume` 流水、累加 `total_spent_micro`）；上游失败或客户端断开且没有 usage 时全额退回（`ReleaseHold`）；进程崩溃遗留超过 15 分钟的 hold 在启动时回收。
- **注册赠送**：`FREETOKEN_SIGNUP_BONUS_MICRO`（默认 0，允许 0–1,000,000,000,000 微美元，即最高 $1,000,000）开启后，新注册用户自动建钱包并写入 `signup_bonus` 流水。
- **用户侧 API**：`GET /api/square`（模型广场：与模型管理列表自动同步，列出所有启用的平台模型——设置了 `public_id` 的以别名作为 `call_id`，未设置的以 `provider/model_id` 出现（与 `/v1/models` 一致），字段为 `call_id`/`display_name`/`public_id` + 分组、原价/折后价含缓存价、折扣倍率与来源、余额状态 `ok`/`insufficient`/`free`；不返回渠道/上游 key 等路由信息；另含平台配额）；`GET /api/wallet`（钱包汇总 + 最近 100 条流水）；`GET /api/summary` 增加 `wallet` 块；`/api/usage` 事件含 `cost_micro`、折扣与价格快照、`cache_read_tokens` / `cache_write_tokens`。
- **控制台页面**：
  - **OVERVIEW** 增加钱包卡片（余额 / 今日消费 / 累计消费 / 累计充值）；Quick start 卡片带 **Create API key** 按钮直达 API Keys 页。
  - **API Keys**：用户创建/管理调用 `/v1` 的 API Key 入口——填写 Key 名称创建（`ft_` 前缀，明文只在创建时展示一次并可复制，服务端只存 SHA-256 哈希）、**数量不限**（不按套餐限制）、列表显示名称/前缀/创建时间/最后使用时间、Revoke 吊销（立即 401）；页面下方附 `curl` 调用示例（Base URL 自动指向 `:8080/v1`）。
  - **模型广场 Models**：只展示三列——**Model**（可调用的模型名称：别名或 `provider/model_id`，下方为显示名/分组）、**Price / 1M**（折后输入/输出价、缓存读取/写入折后价（未单独设价显示 `cache = input`）、原价 `list`）、**Discount**（折扣倍率如 `0.80 ×` 与来源徽标 `special`/`group`/`model`，无折扣显示 `1.0000 (list)`）；不显示渠道、上游模型 key、能力、上下文、来源、余额列。按分组标签与模型名筛选。
  - **账单 Billing**：余额、今日消费、累计消费、累计充值四张卡片 + 钱包流水表（类型、金额、变动后余额、备注/模型/请求）。
  - **Usage** 表格增加 **Cache hit** 与 **Cost** 列（`$x.xxxxxx` 格式，微美元精确展示）。
- **管理员页面（阶段 C 新增）**：
  - **模型管理 Models**：表单与表格新增 **Public ID（对外模型名称，可选别名；不设置时模型以 `provider/model_id` 出现在模型广场）**、模型分组、输入/输出原价与缓存读取/写入原价（按“美元 / 百万 tokens”填写，前端换算为微美元）、模型折扣（按倍率填写，如 `0.80`），并可按分组筛选；表格额外显示缓存价行（未设价显示 `cache = input`）。
  - **模型分组 Groups**：分组 CRUD（名称、描述、分组折扣倍率、排序、启停）；删除分组后其模型变为未分组并回退到模型级折扣。
  - **特殊折扣 Discounts**：为“用户 × 模型”设置覆盖折扣（倍率、备注、过期时间可选，重复保存同一组合即覆盖）；列表显示用户邮箱、模型、过期状态，可移除。
  - **用户管理 Users**：按邮箱/昵称、状态、套餐筛选；查看单个用户详情（钱包、流水最近 50 条、近 30 天用量与事件）；修改套餐/状态/角色；钱包充值（`recharge`）或调整（`adjust`，可为负但余额不得低于 0）。内置守卫：不能封禁/降级自己（`self_guard`），至少保留一名 active 管理员（`last_admin`）。
- 相关管理 API 均位于 `/api/admin/*` 并写审计（`admin.group.*`、`admin.discount.*`、`admin.user.*`）；金额上限 ±$1,000,000、价格上限 $100,000 / 百万 tokens（四个价格字段同限）、`discount_bps` 1..10000。

## 账户安全（密码、邮箱验证与 2FA）

控制台侧栏新增 **账户 Account** 页面，提供以下自助能力（迁移 `0014_accounts`）：

- **修改密码**：`POST /api/auth/password/change`（需会话 + CSRF），校验当前密码与新密码强度（新密码不得与旧密码相同）；修改成功后保留当前会话、吊销该账号的其他所有会话，并写入审计 `auth.password_change`。
- **忘记密码 / 重置**：`POST /api/auth/password/forgot` 按邮箱发送一次性重置链接（`?reset_token=...`，30 分钟有效，同一用户旧 token 立即失效），无论邮箱是否存在都返回相同的 200 文案以防账号枚举；`POST /api/auth/password/reset` 校验 token 后更新密码并吊销该用户全部会话。需配置 SMTP 才能实际发信，未配置时 forgot 仍返回 200 但仅记录日志、不创建 token；`GET /api/auth/features` 会暴露 `smtp_enabled` 供前端提示。
- **邮箱验证**：`POST /api/auth/email/verify/send` 发送验证链接（`?verify_email=...`，24 小时有效，每用户每小时最多 5 封），`POST /api/auth/email/verify` 消费 token 并写入 `users.email_verified_at`。前端在 `boot()` 中识别 URL 里的 `verify_email` / `reset_token` 并自动完成验证或打开重置表单。
- **TOTP 2FA（可选）**：`POST /api/auth/2fa/setup`（校验当前密码，生成 pending secret 与 `otpauth://` 链接）→ `POST /api/auth/2fa/enable`（校验 6 位 TOTP 后启用并一次性返回 10 个恢复码，库里只存 SHA-256；当前会话标记为已完成 2FA，该账号的其他所有会话立即吊销）→ `POST /api/auth/2fa/disable`（需**当前密码 + 未使用过的 TOTP 或恢复码**双重验证，前端禁用表单已同步要求填写验证码）。启用后 `POST /api/auth/login` 在密码正确时不直接建会话，而是返回 `{twofa_required:true, challenge, expires_in:300}`；客户端再调用 `POST /api/auth/2fa/verify`（challenge + 6 位 TOTP 或恢复码）完成登录并签发 `totp_verified = true` 的会话（迁移 `0016_security_hardening`）。challenge 5 分钟有效、**最多 5 次尝试**（`ClaimTwoFAAttempt` 原子预占计数，并发猜测不会超额；验证成功通过 `ConsumeTwoFAChallenge` 原子消费，同一 challenge 并发提交正确码也只会签发一个会话），恢复码一次性使用；`/2fa/enable`、`/2fa/disable` 按用户+操作限流 20 次/10 分钟，同一 TOTP 时间步通过 `users.last_totp_step` 拒绝重放（启用、登录验证、禁用均生效）。
- **邮件发送**：`internal/mailer` 直接走 SMTP（`starttls` / `ssl` / `none`），配置 `FREETOKEN_SMTP_HOST`、`FREETOKEN_SMTP_FROM` 即启用；邮件中的链接基于 `FREETOKEN_CONSOLE_PUBLIC_URL` 拼接。

## 可观测性（/metrics、访问日志、告警）

- **Prometheus 指标 `/metrics`**：数据面（`FREETOKEN_ADDR/metrics`）与控制面（`FREETOKEN_CONSOLE_ADDR/metrics`）均以 Prometheus 文本格式暴露指标（无第三方依赖，`internal/metrics`）：
  - HTTP：`freetoken_http_requests_total{plane,method,route,status}`、`freetoken_http_request_duration_seconds_sum/count{plane,route}`、`freetoken_http_response_bytes_total{plane}`（`route` 使用 chi 路由模板，避免原始路径导致基数爆炸）。
  - 网关：`freetoken_usage_events_total{provider,model,status}`、`freetoken_tokens_total{provider,model,kind}`、`freetoken_cost_micro_total{provider,model}`、`freetoken_upstream_errors_total{provider,code}`、`freetoken_billing_errors_total{op}`（钱包结算/释放、用量入库或 stale hold 回收在重试后仍失败的次数，同时输出 error 日志）。
  - 持久化请求日志：`freetoken_request_logs_dropped_total`（队列溢出或批量写库失败丢失的日志条数，持续非 0 或增长时应检查数据库写入与告警）、`freetoken_request_logs_queue_depth`（当前缓冲队列深度）。
  - 告警：`freetoken_alerts_total{rule,severity}`、`freetoken_alerts_last_fired_timestamp_seconds{rule}`。
  - DB 实时 gauge（每次抓取时刷新）：`freetoken_users_total`、`freetoken_api_tokens_active`、`freetoken_providers_enabled`、`freetoken_models_enabled`、`freetoken_payment_orders_pending`、`freetoken_usage_requests_24h`、`freetoken_usage_errors_24h`。
- **结构化访问日志**：数据面与控制面所有请求在完成后输出一行 JSON `http_request`（slog）：`plane`、`method`、`path`、`route`、`status`、`bytes`、`duration_ms`、`ip`、`request_id`、`user_agent`；流式响应（SSE）保持 `http.Flusher` 不受影响。
- **告警规则**（`internal/alerts`）：
  - `upstream_key_invalid`（critical）：网关收到上游 401/403 并把该上游 API Key 标记为 `invalid` 时触发（labels：`provider`、`key_id`、`http_status`，冷却 1h）。
  - `quota_exhausted`（warning）：平台套餐配额耗尽（`kind=platform`）、钱包余额不足（`kind=wallet`）或上游 API Key 的 RPM/TPM/TPD 配额全部耗尽（`kind=upstream_key`）时触发（冷却 10–15 分钟）。
  - `upstream_5xx_spike`（critical）：后台监控每分钟检查最近 5 分钟窗口，单渠道请求数 ≥ 5、上游 5xx ≥ 5 且 5xx 占比 ≥ 25% 时触发（按渠道冷却 10 分钟）。
  - 告警同时：写入结构化 `alert fired` 日志、计入 `/metrics`、保存在内存最近 200 条（`GET /api/admin/alerts`，管理后台 **告警 Alerts** 页），并可通过 `FREETOKEN_ALERT_WEBHOOK_URL` POST JSON `{id, rule, severity, message, labels, fired_at}` 推送（带 `X-Freetoken-Alert: <rule>` 头）；当 SMTP 已启用且 `FREETOKEN_ALERT_EMAILS` 非空时，还会异步向收件人列表发送邮件（主题 `[freetoken][<severity>] <rule>`）。
  - 健康巡检告警：定时巡检发现上游 API Key 新变为 `invalid` 时触发 `upstream_key_invalid`（labels 带 `source=health_check`，冷却 30m）。
- **`/metrics` 可选鉴权**：设置 `FREETOKEN_METRICS_TOKEN`（≥8 字符且不含空白）后，数据面与控制面的 `/metrics` 都要求携带 `Authorization: Bearer <token>` 或 `?token=<token>`，未携带或错误返回 `401 metrics_unauthorized`（使用常量时间比较）。同时健康巡检还会暴露 `freetoken_health_checks_total{provider,status}`、`freetoken_health_keys_total`、`freetoken_health_keys_ok`、`freetoken_health_keys_invalid`。

## 健康巡检、账单发票、Embeddings 与请求日志（P1）

- **上游 API Key 定时健康巡检（`internal/health`）**：后台按 `FREETOKEN_HEALTH_INTERVAL`（默认 `15m`，范围 1m–24h，设为 `0` / `off` / `disabled` 关闭定时任务）对所有已启用、未吊销的上游 API Key 复用 Test 探活（`GET {base}/models`），更新 key 状态并把每次结果写入 `upstream_key_checks` 历史表（含延迟与错误详情）；新变 `invalid` 的 key 会触发 `upstream_key_invalid` 告警（冷却 30 分钟）。管理端新增侧栏 **Health** 页面：
  - `GET /api/admin/health`：返回最近一次巡检报告 `last`、最近 100 条巡检记录 `checks`、`interval_seconds` 与 `enabled`。
  - `POST /api/admin/health/check`：立即手动触发一轮全量巡检（防重入，整体 2 分钟超时），写入审计 `health.check`。
- **账单 CSV 导出与发票（迁移 `0015_p1_p2`）**：
  - 用户端 CSV 导出（UTF-8、`Content-Disposition: attachment`、金额固定 6 位小数的精确美元值）：
    - `GET /api/usage/export?days=30`：导出最近 `days` 天（1–365）个人用量明细（上限 5 万行）。
    - `GET /api/wallet/export`：导出全部钱包流水（上限 5 万行）。
    - `GET /api/orders/export`：导出个人订单（上限 1 万行）。
  - 管理端 CSV 导出：`GET /api/admin/usage/export`（支持 `days`、`user_id`、`model`、`provider`、`status`、`error_code` 等过滤）、`GET /api/admin/orders/export?status=paid`。
  - 发票（`invoices` 表，每单唯一 `invoices_order_key`）：
    - 仅 `paid` 状态的订单可申请：`POST /api/orders/{id}/invoice`（JSON：`title` 抬头、`tax_id` 税号可选、`email` 接收邮箱；同一订单重复申请幂等返回已有发票 `existing: true`），发票编号形如 `INV-YYYYMMDD-XXXXXXXX`。
    - `GET /api/invoices`、`GET /api/invoices/{id}`、`GET /api/invoices/{id}/download`（下载自包含、可直接打印/另存 PDF 的 HTML 发票，所有字段经 HTML 转义；本人或管理员可见）。
    - 管理端：`GET /api/admin/invoices?status=issued&limit=&offset=` 列表（含用户邮箱）、`POST /api/admin/invoices/{id}/void` 作废（作废后 HTML 上标注 `VOID` 并记录 `voided_at`）。
- **`/v1/embeddings` 与 `/v1/models` 完整字段**：
  - `POST /v1/embeddings`（兼容 `/embeddings` 路径容错）：OpenAI 协议适配器实现 `EmbeddingAdapter` 可选接口转发上游 `/embeddings`（`model` 替换为上游 `model_id`，支持 `string` / 字符串数组 / 数字数组输入并估算输入 token）。候选模型要求启用且声明了 `Capabilities.Embedding`（可在模型管理中设置或用 Probe 回填），不支持 embeddings 的适配器跳过；完整复用 chat 的配额预占、钱包 hold/settle（仅按输入价计费）、上游 key 轮询与首字节前 429/5xx 冷却降级，响应透传并返回 `X-Request-Id` / `X-Provider` / `X-Model` 头。
  - `GET /v1/models`：每条模型在标准 `id`/`object`/`created`/`owned_by`/`root` 之外补齐 `parent`、`permission` 以及扩展字段 `context_window`、`capabilities`（`chat`/`tools`/`vision`/`embedding`）、`pricing`（`free` 与四个微美元单价 `input_micro`/`output_micro`/`cache_read_micro`/`cache_write_micro`）。
- **请求日志持久化检索**：访问日志中间件通过 `metrics.NoteRequest` 补充用户 ID、模型/渠道与错误码，请求结束后由 `internal/requestlog.Writer`（4096 缓冲 channel，100 条或 2 秒触发批量写入，进程退出前 drain）异步写入 `request_logs` 表，不阻塞业务请求；仅记录路径与路由模板，不记录查询串和请求体。管理端新增侧栏 **Request logs** 页面（`GET /api/admin/request-logs`）：支持 `hours`（默认 24，1–2160）或 RFC3339 `since`/`until`、`plane`、`method`、`status`、`route`、`user_id`、`provider_id`、`model_id`、`error_code` 及关键词 `q`（模糊匹配 path/route/user_agent/model_id）过滤与分页，并返回当前窗口内可筛选的 `planes`/`routes`/`methods` 下拉选项。

## 中国区（`cn`）开放（P2-5）

- `FREETOKEN_REGION` 接受 `global`（默认）或 `cn`；注册新用户时该值直接写入 `users.region`。
- 选择 `cn` 后所有控制台功能、`/v1` 接口、支付与计费能力均正常开放，无额外区域封锁；若需面向中国大陆直连，只需把渠道 Base URL 配为可直连的上游地址并去掉 `FREETOKEN_UPSTREAM_PROXY` 即可。

## 管理后台（管理员）

用 CLI 创建或提升管理员账号（`role=admin`），然后用该账号登录控制台即可看到侧栏 **ADMIN** 分组：

```bash
freetoken admin create -email admin@example.com -password 'a-strong-passphrase'
```

当前已实现（阶段 A + B + C + P0 + P1/P2）：

- **渠道管理 Channels**：渠道管理的本质就是接入上游大模型资源（品牌厂商或第三方中转）。新建/编辑上游厂商（`id`、名称、协议 openai/anthropic/gemini、HTTPS base URL、免费额度说明、启停）；保存后即时刷新出站域名白名单，新渠道立刻可被路由；禁用厂商立即从 `/v1/models` 与候选中移除。
  - **新建渠道向导（3 步）**：① 填渠道信息与 API 地址 → `POST /api/admin/providers` 建渠道；② 录入上游 API Key（`POST /api/admin/providers/{id}/keys`）；③ 点 **Fetch models from /models** 拉取上游模型（使用已保存的上游 API Key）。当上游 `/models` 响应带价格信息时会标注每个模型的 **free / paid**（如 OpenRouter 的 `pricing.prompt`/`pricing.completion`，或 `:free` 后缀；仅返回模型 id 的厂商显示 `—`，需在模型管理中手动标记），顶部汇总免费/付费数量，点 **Add** 创建时按此设置 `is_free`。也可直接在 **Manual model ids** 文本框手填（一行一个或逗号分隔），设置优先级/输入输出价/`is_free` 后批量创建模型。即使拉取失败也可只靠手工模型 id 完成接入。已有渠道仍可在下方 **Upstream API keys** 与 **Fetch models from upstream** 卡片中管理 key 与补拉模型。
- **上游 API Key 池 Upstream API keys**：管理员为渠道录入平台持有的上游 key（独立加密域存储，界面只显示 `••••` 尾号），这是平台所有模型请求的唯一供给。候选选择：`上游 API Key 轮询（最久未用优先）→ 失败冷却后切换下一个 key/渠道`。平台流量同时受两层配额约束——key 自身按模型计的 RPM/RPD/TPM/TPD 与用户套餐的平台配额。支持逐个 key 的探活（Test）、启停、改名、**模型范围（Model filter）**与吊销；坏 key（上游 401/403）会被自动标记 `invalid` 并剔除出轮询，429 标记 `rate_limited` 并冷却，池内剩余 key 继续服务。**Model filter** 把 key 绑定到特定上游模型：逗号分隔的模型 ID，`前缀*` 表示前缀匹配（如 `kimi-*`），留空表示该 key 可服务渠道下所有模型；路由（含能力探测 Probe）只会把模型与匹配其 filter 的 key 配对，避免用错 key 产生 404/403 噪声。Overview 显示用户当日平台用量。没有全局开关：上游 API Key 池就是唯一供给，吊销/停用 key 或停用渠道即可下线对应模型。
- **模型管理 Models**：模型广场的数据源；按厂商/分组/关键词筛选，新增/编辑模型的**对外模型 ID（Public ID / 别名，表格新增 Public ID 列，可按别名搜索）**、显示名、能力（chat/tools/vision/embedding）、上下文、优先级、上游配额（RPM/RPD/TPM/TPD）、是否免费（仅展示/定价提示）、启停、定价与折扣、所属分组（见上一节）；模型行提供 **Probe 能力探测**（向真实上游发 chat/tools/vision 微型请求，一键回填能力声明；`apply=true` 时写回模型行）、**Delete 删除**（永久删除模型，其特殊折扣随之删除，用量/钱包历史保留数字引用；`model_id` 释放后可重新创建）；`Fetch models from upstream` 可用临时 key 或已登记的上游 API Key 拉取上游 `/models` 并逐个加入；响应中的 `models` 条目为 `{id, free, tools?, vision?}`，`free` 为 `true`/`false`（上游带价格信息时）或省略（无法判断），`tools`/`vision` 取自 OpenRouter 风格的 `supported_parameters` / `input_modalities` 元数据，保存后列表行以徽标展示并在 Add 时预填。
- **模型接入自检 Self-check**：模型行提供 **自检** 按钮（`GET /api/admin/models/{id}/selfcheck`），一次性跑完整条接入链路并逐项给出结果与修复提示：模型是否启用 → 渠道是否存在/启用/协议是否受支持 → 出站地址是否被策略放行 → 是否有上游 API Key 覆盖该模型（考虑 `model_filter`）→ chat/tools/vision 实时探测（内部复用 Probe，不扣钱包、不消耗配额）→ 声明能力与探测结果是否一致（不一致给 warn 与一键 Probe+apply 提示）→ temperature 白名单 → 定价。每项状态为 `ok` / `warn` / `fail`，全部无 `fail` 时 `ok=true`；失败项附带 `hint` 指明去哪个页面改什么。
- **模型参数 quirk（声明式）**：`models.quirks` 可声明上游的特殊限制，目前支持 **temperature 白名单**（`temperature_allowed`，如 Kimi 仅接受 `0, 0.6, 1`）：请求携带的温度不在白名单时**就近吸附**到最近允许值（并列取较小值），响应头 `X-Freetoken-Quirks` 记录改写（如 `temperature 0.7 -> 0.6`），不再等上游返回 400。请求失败时错误体附带 `attempts` 数组（每个候选 key 的 `error_code`、上游 `detail`、`latency_ms`）与 `detail`（命中的具体配额限额，如 `RPM: 10 requests/min on the free plan`），便于客户端与排障直接定位根因。
- **模型分组 Groups / 特殊折扣 Discounts / 用户管理 Users**：见上一节“计费、钱包与模型广场（阶段 C）”。
- **钱包余额在线充值（Wallet top-up）**：**账单 Billing** 页顶部常驻 *Top up wallet* 卡片，支持 $10 / $25 / $50 / $100 预设档位与自定义金额（单笔范围 **$1 ～ $10,000**，`FREETOKEN_PLAN_PRICES` 为空时也不受影响）。通过 `POST /api/orders` 传 `{"kind":"wallet","amount_micro":N,"provider":"usdt"}` 创建（`payment_orders.kind='wallet'`, `plan='wallet'`，兼容迁移 `0017_wallet_topup`）；链上确认数/微信回调确认到账（或管理员在 Orders 页 *Mark paid* 人工确认）后在同一事务内幂等入账到 `user_wallets.balance_micro` 与 `total_recharged_micro`，并写入 `wallet_ledger`（`kind='recharge'`，`request_id` 绑定订单 ID 且有部分唯一索引防重复入账），**不改变用户套餐**。发票描述自动显示为 "freetoken wallet balance top-up"。若未配置任何支付渠道，卡片仍可见并提示管理员配置环境变量，购买按钮置灰。支付能力查询 `GET /api/plans` 额外返回顶层 `methods` 数组与 `topup`（`min_micro` / `max_micro` / `presets_micro` / `available`），`payments_enabled` 按是否存在可用支付渠道判定。
- **订单 Orders 与套餐自助升级**：用户在 **账单 Billing** 页的 *Plans & upgrade* 卡片自助购买 `plus` / `pro` / `team`（每单 30 天，同套餐续费在现有到期时间上顺延 30 天），支持三类收款方式（订单金额以美元计价，`amount_micro` 为微美元、`currency = USD`）：**微信支付 Native 扫码**（`POST /api/orders` 返回 `code_url` 与服务端渲染的二维码，微信仅支持人民币结算，金额按 `FREETOKEN_WECHAT_CNY_RATE` 折算为人民币并在 `payment.pay_amount` / `payment.currency = CNY` 返回；支持主动查单 `POST /api/orders/{id}/check` 与 `POST /api/payments/wechat/notify` 回调，回调先用 API v3 key 解密再用签名查单二次确认后才开通）、**TRC20 USDT / USDC 转账**（按 `FREETOKEN_CRYPTO_USDT_RATE` 折算，并为每笔待支付订单附加唯一的微单位偏移量以便链上精确匹配；通过 TronGrid 查询 `to` 地址、合约与精确金额后结算）与 **ERC20 USDT / USDC 转账**（`usdt_erc20` / `usdc_erc20`，见下）。订单状态 `pending → paid / expired / cancelled`，`payment_events` 记录已结算事件（幂等）；套餐到期后有效套餐自动回退为 `free`（`users.plan_expires_at`）。管理员在 **订单 Orders** 页查看全部订单，并可对 pending 订单 *Mark paid* 人工确认（例如链上浏览器 API 不可用时）。
- **ERC20 收款与管理员强制 2FA（P2）**：
  - **ERC20 USDT / USDC**：配置 `FREETOKEN_CRYPTO_ERC20_ADDRESS`（`0x` + 40 位十六进制以太坊地址，与 TRC20 的 `FREETOKEN_CRYPTO_ADDRESS` 相互独立，可同时开启）后，下单方式中出现 `usdt_erc20` / `usdc_erc20`（合约分别为 `0xdAC17F958D2ee523a2206206994597C13D831ec7` 与 `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48`，均为 6 decimals）。核对收款地址、合约、精确微单位金额（含唯一微偏移量）、入账时间（不早于订单创建前 2 分钟）与**区块确认数**（默认 ≥ 12），确认后按订单类型幂等入账钱包余额或升级套餐。查单支持两条通道：
    - **原生以太坊 JSON-RPC（免 API Key，默认）**：通过 `eth_getLogs` 查询 `Transfer(address,address,uint256)` 事件（按 topic 过滤收款地址与合约），用 `eth_getBlockByNumber` 取块时间戳、`eth_blockNumber` 计算确认数。只要设置了 `FREETOKEN_CRYPTO_ERC20_RPC_URL` 就走该通道；未显式配置 `FREETOKEN_CRYPTO_ERC20_API_URL` 且未配置 `FREETOKEN_CRYPTO_ERC20_API_KEY` 时，默认自动使用公共节点 `https://ethereum-rpc.publicnode.com`。
    - **Etherscan 兼容 API（需 Key）**：设置 `FREETOKEN_CRYPTO_ERC20_API_KEY` 或显式指定 `FREETOKEN_CRYPTO_ERC20_API_URL`（默认 `https://api.etherscan.io/v2/api`，Etherscan V1 已废弃）且 `FREETOKEN_CRYPTO_ERC20_RPC_URL` 为空时使用，通过 `module=account&action=tokentx` 查单；V2 自动补 `chainid=1` 并保留自定义 URL 查询参数。
  - **链上确认数与金额防重（安全加固）**：TRC20 查单在匹配 `token_info.address` 合约、6 位小数与精确金额外，还通过 `/wallet/getnowblock` 与 `/wallet/gettransactioninfobyid` 校验交易执行结果（`receipt.result` 为空或 `SUCCESS`）和确认数（默认 ≥ 19），确认数不足保持 `pending`；待支付加密订单受部分唯一索引 `(provider, pay_address, crypto_amount) where status = 'pending'` 保护，并发下单撞尾数时自动换金额与新订单号重试。
  - **管理员强制 2FA**：`FREETOKEN_ADMIN_REQUIRE_2FA=true` 时，管理员必须**启用 TOTP 且当前会话已通过 2FA 验证**（`sessions.totp_verified = true`）才能访问任何 `/api/admin/*`；未启用 2FA、或仅密码登录（含启用 2FA 前的旧会话），均返回 `403 admin_2fa_required`。`/api/me` 与 `/api/summary` 返回 `session_totp_verified`，前端门禁据此引导去 **Account** 启用 2FA，或提示退出后用身份验证器验证码重新登录。`/api/auth/2fa/*` 不在 admin 路由组内，因此绑定流程本身不会被锁死。
- **用量与请求日志 Usage & logs**：侧栏 ADMIN 分组新增全局用量页（`GET /api/admin/usage`，仅管理员）。支持按时间窗口 `days`（1–90，默认 7）、`user_id`、`model`、`provider`、`status`（`ok` / `error` / 具体状态）、`error_code`、`request_id` 过滤与 `limit` / `offset` 分页。响应包含：`summary`（请求数、成功/失败数、输入输出 token、费用、平均延迟）、`series`（按 UTC 日聚合的请求/错误序列，前端渲染为绿色成功/红色失败柱状图）、`by_model` / `by_provider` / `by_user`（Top 20 聚合）、`error_reasons`（按 `status + error_code` 的失败原因分布）、`events`（带用户邮箱的请求日志明细，按时间倒序）以及当前窗口内可选的 `models` / `providers` / `statuses` / `error_codes` 过滤选项。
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
| `FREETOKEN_REGION` | `global` | `global` / `cn`；两者均已开放，写入新用户的 `region` 字段，功能无区域限制 |
| `FREETOKEN_SESSION_TTL` | `168h` | 会话有效期，范围 1h–2160h |
| `FREETOKEN_UPSTREAM_TIMEOUT` | `90s` | 上游请求超时，范围 5s–10m |
| `FREETOKEN_MAX_BODY_BYTES` | `1048576` | `/v1` 请求体上限 |
| `FREETOKEN_SEED_CATALOG` | `true` | 启动时 upsert 内置目录 |
| `FREETOKEN_ALLOW_PRIVATE_EGRESS` | `false` | 仅开发环境可开启，生产环境开启会启动失败 |
| `FREETOKEN_SIGNUP_BONUS_MICRO` | `0` | 新用户注册赠送的钱包金额（微美元，1 美元 = 1,000,000；范围 0–1,000,000,000,000，即最高 $1,000,000）；0 表示不赠送 |
| `FREETOKEN_UPSTREAM_PROXY` | 空 | 上游调用走指定代理（`http://`、`https://`、`socks5://`、`socks5h://`）。用于本机或机房无法直连 Groq/Cerebras 等厂商的网络；设置后目标域名解析与 IP 校验由代理完成，厂商域名 allowlist、HTTPS 与禁重定向仍然生效 |
| `FREETOKEN_TRUST_PROXY` | `false` | 是否信任 `X-Forwarded-For` |
| `FREETOKEN_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `FREETOKEN_PLAN_PRICES` | `plus=29,pro=99,team=299` | 自助购买套餐的价格（美元 / 30 天），如 `plus=29.9,pro=99,team=299` |
| `FREETOKEN_WECHAT_MCHID` / `FREETOKEN_WECHAT_APPID` / `FREETOKEN_WECHAT_SERIAL_NO` | 空 | 微信支付 v3 商户号、应用 ID、商户证书序列号；与下面三项同时配置后才启用微信收款 |
| `FREETOKEN_WECHAT_API_V3_KEY` | 空 | 微信支付 API v3 密钥（32 字节），用于回调解密 |
| `FREETOKEN_WECHAT_PRIVATE_KEY_FILE` | 空 | 商户 API 私钥 PEM 文件路径（`apiclient_key.pem`） |
| `FREETOKEN_WECHAT_NOTIFY_URL` | 空 | 微信支付回调地址（公网 HTTPS，指向 `https://<host>/api/payments/wechat/notify`） |
| `FREETOKEN_WECHAT_API_BASE` | `https://api.mch.weixin.qq.com` | 微信支付 API 基地址（测试环境可指向 mock） |
| `FREETOKEN_WECHAT_CNY_RATE` | `7.2` | 微信支付仅支持人民币结算，1 美元折合人民币元（用于把美元订单金额换算为微信应收金额） |
| `FREETOKEN_CRYPTO_ADDRESS` | 空 | TRC20 收款地址（TRON 地址，T 开头）；配置后启用 USDT/USDC 收款 |
| `FREETOKEN_CRYPTO_USDT_RATE` | `1.0` | 1 USDT/USDC 折合美元（用于计算应收金额） |
| `FREETOKEN_CRYPTO_TRONGRID_URL` | `https://api.trongrid.io` | TronGrid API 基地址（查询 TRC20 转账） |
| `FREETOKEN_CRYPTO_TRON_API_KEY` | 空 | TronGrid API Key（可选，提高查询限额） |
| `FREETOKEN_CRYPTO_ERC20_ADDRESS` | 空 | ERC20 收款地址（`0x` 开头 40 位十六进制地址）；配置后启用 `usdt_erc20` / `usdc_erc20` 收款 |
| `FREETOKEN_CRYPTO_ERC20_API_URL` | `https://api.etherscan.io/v2/api` | Etherscan 兼容 API 基地址（仅在 `FREETOKEN_CRYPTO_ERC20_RPC_URL` 为空时使用） |
| `FREETOKEN_CRYPTO_ERC20_RPC_URL` | 无 Key 且未显式设 `API_URL` 时默认 `https://ethereum-rpc.publicnode.com` | 以太坊 JSON-RPC 节点地址（非空即优先用 `eth_getLogs` 免 Key 查账） |
| `FREETOKEN_CRYPTO_ERC20_API_KEY` | 空 | Etherscan API Key（建议配置，避免公共额度限流） |
| `FREETOKEN_CRYPTO_TRC20_CONFIRMATIONS` | `19` | TRC20 订单结算所需最小区块确认数（0–100000；0 仅建议在本地开发/测试关闭） |
| `FREETOKEN_CRYPTO_ERC20_CONFIRMATIONS` | `12` | ERC20 订单结算所需最小区块确认数（0–100000；0 仅建议在本地开发/测试关闭） |
| `FREETOKEN_CONSOLE_PUBLIC_URL` | `http://127.0.0.1:8081` | 控制台对外访问地址，用于拼接验证邮件 / 重置密码邮件中的链接（如 `https://console.example.com`） |
| `FREETOKEN_SMTP_HOST` / `FREETOKEN_SMTP_FROM` | 空 | SMTP 主机与发件人；两者同时配置后启用邮件发送（邮箱验证、忘记密码）。`FROM` 未填且 `USER` 是邮箱时默认取 `USER` |
| `FREETOKEN_SMTP_PORT` | `587` | SMTP 端口（1–65535；隐式 TLS 常用 465） |
| `FREETOKEN_SMTP_USER` / `FREETOKEN_SMTP_PASS` | 空 | SMTP 认证用户名与密码；`USER` 为空时不做认证 |
| `FREETOKEN_SMTP_TLS` | `starttls` | `starttls` / `ssl`（隐式 TLS）/ `none` |
| `FREETOKEN_ALERT_WEBHOOK_URL` | 空 | 告警 webhook 地址（http/https）；配置后每条告警会 POST JSON 到该地址 |
| `FREETOKEN_ALERT_EMAILS` | 空 | 告警邮件收件人列表（逗号分隔的邮箱地址，每项须含 `@`）；需同时启用 SMTP 才会实际发送 |
| `FREETOKEN_METRICS_TOKEN` | 空 | `/metrics` 访问令牌（≥8 字符且不含空白）；非空时抓取指标须带 Bearer token 或 `?token=` |
| `FREETOKEN_HEALTH_INTERVAL` | `15m` | 上游 API Key 定时健康巡检周期（1m–24h）；设为 `0` / `off` / `disabled` 关闭后台定时巡检（仍可手动触发） |
| `FREETOKEN_ADMIN_REQUIRE_2FA` | `false` | 为 `true` 时强制所有管理员启用 TOTP 2FA 且当前会话已完成 2FA 验证，否则访问 `/api/admin/*` 返回 403 `admin_2fa_required` |

## 目录结构

```
cmd/freetoken/          单二进制入口：serve / migrate / seed / admin / genkey
cmd/devdb/              无 Docker 本地开发用的 PostgreSQL 18 启动器
cmd/smoke/              真实上游冒烟工具（经上游 API Key 池，按 /v1/models 逐厂商检查）
internal/config/        环境变量加载与强校验
internal/db/            pgx 连接、内嵌 SQL 迁移、用量分区维护
internal/store/         所有 SQL 访问（用户/会话/上游 API Key/token/配额/用量/审计/分组/定价/钱包）
internal/vault/         KEK → 平台子密钥 → 上游 API Key AES-256-GCM 信封加密
internal/auth/          argon2id 口令、邮箱与密码校验、token 生成与哈希
internal/catalog/       厂商/模型类型 + Top 10 种子（37 个模型）
internal/upstream/      openai / anthropic / gemini 协议适配器（SSE 归一化）
internal/gateway/       候选路由、配额预占、冷却、失败分类与降级、探活、计费预扣与结算
internal/egress/        出站防护：域名 allowlist、DNS→IP 校验、禁重定向
internal/httpapi/       数据面 /v1（Bearer ft_ 鉴权、SSE 透传、chat/embeddings、记账）
internal/console/       控制面 /api + 内嵌控制台静态资源（含模型广场 / 账单发票 / 导出 / 健康巡检 / 请求日志 / 管理后台接口）
internal/health/        上游 API Key 定时与手动健康巡检（历史落库 + 失效告警 + 指标）
internal/requestlog/    请求日志异步批量落库 Writer（request_logs 表）
internal/alerts/        告警规则、冷却去重、webhook 与邮件通知回调
internal/mailer/        SMTP 邮件发送（验证/重置密码、告警邮件）
internal/plans/         套餐限额（free / plus / pro / team）
internal/ratelimit/     固定窗口限流（登录、注册）
migrations/             内嵌 SQL 迁移（embed.FS）
web/                    内嵌控制台（web/dist/index.html）
scripts/smoke.sh        冒烟脚本入口
docs/                   选型安全审计报告、技术方案 v1（BYOK 架构已废弃，见文中修订说明）
```

## 安全设计要点

- **上游 API Key 加密**：`FREETOKEN_MASTER_KEY`（KEK）只存在环境变量；上游 API Key 由 KEK 派生的平台子密钥（`freetoken/platform-credential/v1`）以 AES-256-GCM 加密入库，AAD 绑定 `upstreamAPIKeyID|providerID`，密文搬移到其他 key/厂商无法解密；接口只返回 `••••` 尾号，明文永不落库。
- **TOTP Secret 落库加密**：TOTP secret 由独立域分离子密钥（`freetoken/totp-secret/v1`）以 AES-256-GCM 加密后存储（前缀 `enc:v1:`），AAD 绑定 `totp-user|<userID>`，防止数据库拖库或跨行换密；升级前已存在的明文 secret 在下次使用时通过 CAS 自动加密迁移（惰性升级，无需停机脚本）。
- **口令与会话**：argon2id（m=65536, t=1, p=4）+ 弱口令黑名单；未知账号登录也执行一次哈希以均衡耗时；会话 token 只存 SHA-256，Cookie 为 `HttpOnly + Secure + SameSite=Lax`。
- **账户安全**：修改密码保留当前会话并吊销其他会话，重置密码吊销全部会话；邮箱 token / 2FA challenge / 恢复码只存 SHA-256 或哈希摘要，一次性使用且带有效期；忘记密码响应不区分邮箱是否存在；TOTP 启用需密码 + 验证码，禁用需密码 + TOTP/恢复码；2FA 挑战尝试计数与挑战消费均为原子操作，已使用的 TOTP 时间步严格递增防重放；钱包预冻结在每次实际调用上游前按当前候选价格原子对账（免费候选释放旧 hold，付费候选冻结不足仅跳过该候选、仍可降级到免费候选），结算/释放/用量入库失败自动重试 3 次并记录错误日志与 `freetoken_billing_errors_total` 指标，服务每 10 分钟后台回收超过 2 小时的异常冻结。
- **Web 与导出加固**：控制台响应启用 `Content-Security-Policy`（`script-src` 仅允许嵌入内联脚本的精确 SHA-256 哈希，不放行 `'unsafe-inline'` 脚本），并在 TLS 或生产环境下返回 `Strict-Transport-Security`；数据面不无条件信任 `X-Forwarded-For`（移除 `middleware.RealIP`），访问日志与控制面一致按 `FREETOKEN_TRUST_PROXY` 决定是否采信代理头，避免日志 IP 伪造；CSV 导出对 `= + - @`、Tab/CR 开头的非纯数字单元格前置 `'` 防止 Excel 公式注入；上游错误详情在截断前会先脱敏 `sk-*`、`Bearer *`、URL `?key=`、`api_key=` 等密钥模式，再返回给调用方。
- **流式与诊断安全**：流式请求对单次上游读应用 `FREETOKEN_UPSTREAM_TIMEOUT` 作为空闲超时（超时关闭上游连接并记 `upstream_stream_timeout`，健康的长流不受总时长硬限制）；`FREETOKEN_DEBUG_SSE=1` 在 `FREETOKEN_ENV=production` 下强制忽略，开发环境开启时 dump 目录权限 `0700`、文件权限 `0600`。
- **多实例限流边界**：进程内登录/注册/2FA 限流器与上游 key 冷却均为单实例内存态，多实例部署不共享计数；生产模式启动时会打印告警日志，多副本部署请在入口网关统一限流或为管理后台配置会话粘滞路由。
- **可观测性**：访问日志与持久化 `request_logs` 只记录路径与路由模板，不记录查询串、请求体或令牌；`/metrics` 不包含密钥明文（上游 key 只出现在告警标签 `key_id` 与日志中的掩码 `key_hint`），支持通过 `FREETOKEN_METRICS_TOKEN` 开启 Bearer/query token 鉴权（常量时间比较）；告警 webhook 与邮件均为异步发送，失败只记日志不阻塞业务请求；发票 HTML 下载对抬头、税号、邮箱等全部用户输入做 HTML 转义防 XSS；管理员强制 2FA 不影响未认证会话完成 2FA 绑定。
- **CSRF**：控制面所有写操作要求 `X-Requested-With: freetoken`，并校验 `Origin` 与 Host/允许列表一致。
- **SSRF 防护**：出站仅允许已登记渠道的域名；自定义 `DialContext` 在 DNS 解析后校验 IP，拒绝回环、私网、链路本地、云元数据、CGNAT、NAT64/6to4 映射地址；禁止跟随重定向。
- **降级边界**：仅在首字节返回前对 429/5xx/超时重试下一个候选；401/403 把上游 API Key 标记 `invalid` 并剔除出轮询；流式响应一旦开始输出不再重试。
- **多租户隔离**：所有 token/用量/钱包查询都带 `user_id` 条件；跨用户访问返回 404。上游 key 仅管理员可见（且只显示尾号），普通用户没有任何上游凭据入口。
- **配置强校验**：生产环境禁止非回环控制面、禁止 `FREETOKEN_COOKIE_SECURE=false`、禁止私网出站、拒绝非 Postgres 连接串与弱/全零主密钥。

## 测试

```bash
go test ./... -timeout 15m
```

- 纯单元测试：`config`（含确认数配置校验）、`vault`（上游 Key 与 TOTP secret 信封加密）、`auth`（含 TOTP RFC 6238 向量）、`upstream`、`egress`、`metrics`（指标渲染、标签转义、访问日志中间件与 SSE Flusher 透传）、`payments`（链上块高解析与尾数分配）、`console`（CSV 公式中和、CSP 哈希与 HSTS）、`alerts`（冷却抑制与过期清理）、`httpapi`（流空闲超时看门狗与生产禁 dump）、`requestlog`（队列溢出丢弃指标）
- 端到端测试（`internal/e2e`）：使用 `embedded-postgres` 拉起真实 PostgreSQL 18 + `httptest` 模拟上游，覆盖注册/登录/CSRF、上游 API Key 加密与租户隔离、套餐限制、流式与非流式、429 降级与冷却、上游 API Key 标 invalid、token 吊销、用量账本；阶段 C 追加 `TestStorePricingBilling`（分组/折扣覆盖链/费用算术含缓存价与回退/`hold-settle-退款-过期回收`/用户管理）、`TestBillingPlatformModel`（模型广场、预扣与 402、缓存 token 结算快照、失败释放、注册赠送）、`TestAdminBilling`（分组/折扣/用户管理 API、自封与最后管理员守卫、钱包充值调整、缓存价 PATCH 校验、审计）、`TestPlatformServableDecoupled`（付费模型 `is_free=false` 走上游 API Key 池并被钱包结算、停用模型后不可见/404、管理员 PATCH 切换持久化）、`TestPlatformPool`（上游 API Key CRUD/加密/探活/坏 key failover/审计）、`TestModelPublicAlias`（对外模型 ID：同别名多渠道 `/v1/models` 只列一次、按优先级路由与停用/改优先级降级、上游 429 跨渠道降级、`provider/model_id` 直连、别名校验与清除、模型广场仅发布有 `public_id` 的模型且不泄漏渠道/上游 key）、`TestAccountSecurityFlow`（邮箱验证、修改密码与其他会话吊销、忘记/重置密码、TOTP 2FA 设置/启用/登录 challenge/恢复码/关闭，内置 mock SMTP 校验真实发信）、`TestAdminUsageExplorer`（管理端全局用量：时间窗口、用户/模型/渠道/状态/错误码/request_id 过滤、聚合与失败原因分布、分页、参数校验与权限）、`TestObservabilityMetricsAlertsAndAccessLogs`（双平面 `/metrics`、路由模板计数、上游 key 失效/配额耗尽/上游 5xx 升高三条告警规则、webhook 推送与去重冷却、管理员告警列表权限）、`TestEndToEndPlatformFlow`（完整平台模式链路，含 `cmd/smoke`）；P1/P2 追加 `TestEmbeddingsAndModelsFields`（`/v1/embeddings` 透传与计费、无 embedding 能力拒绝、`/v1/models` 完整字段）、`TestHealthInspectionScheduledAndManual`（定时/手动巡检、历史落库与新变 invalid 告警）、`TestBillingExportsAndInvoices`（用户/管理员 CSV 导出、paid 校验、发票幂等、HTML 转义与下载、管理员作废）、`TestRequestLogsPersistedAndSearchable`（`request_logs` 落库与多条件过滤）、`TestERC20CryptoPayment`（ERC20 下单方式、错误金额/合约不匹配、精确金额链上结算升级套餐）、`TestAdminRequire2FA`（强制 2FA 拦截 403 与 `/2fa` 流程不锁死）、`TestAlertEmailsDeliveredViaSMTP`（mock SMTP 实际收到告警邮件）、`TestMetricsTokenAuthentication`（双平面 401/Bearer/query token 鉴权）与 `TestCNRegionRegistration`（`cn` 区域配置与用户注册）。
- 安全审计 P0/P1 回归测试：`TestGatewayFailoverBillingReconciliation`（免费→付费与付费→免费故障转移的钱包冻结对账、付费候选余额不足仍可降级免费候选且零残留 hold、402 无残留 hold）、`TestCryptoOrderConcurrentAmounts`（16 路并发加密下单金额两两不重复）、`TestTwoFAConcurrencyAndReplay`（并发 40 次错误猜测严格封顶 5 次、挑战消费仅 1 个赢家、TOTP 时间步防重放、HTTP 10 路并发正确码只签发 1 个会话），并扩展了 `TestAccountSecurityFlow`、`TestERC20CryptoPayment`（确认数不足保持 pending）、`TestPaymentsSelfServicePlanUpgrade`、`TestAdminRequire2FA`（纯密码旧会话在开启强制 2FA 后仍被拦截）与 `TestStorePricingBilling`（`AdjustWalletHold` 增减对账与 `ChargeWallet` 幂等）。
- 首次运行 e2e 需要下载嵌入式 PostgreSQL 二进制，耗时约 1 分钟。

## 已知限制与路线图

- 目录里的免费额度（RPM/RPD/TPM/TPD）是快照数据，需要定期复核；目前无后台自动刷新。
- 已实现 `openai`、`anthropic`、`gemini` 三种协议适配器；`/v1/embeddings` 与补齐字段的 `/v1/models` 已开放，但当前仅 OpenAI 协议适配器实现了上游 embeddings 转发（Anthropic/Gemini 原生 embeddings 适配与 embeddings 的模型 Probe 探测尚未实现，embedding 能力可在模型管理中勾选）。
- 对外模型 ID（`public_id` 别名）已支持同别名跨渠道归一化与降级，模型广场与模型管理列表自动同步（无别名的模型以 `provider/model_id` 出现）；更细的别名级定价/别名级配额尚未实现（价格与折扣仍按底层 `provider/model_id` 模型行解析，同一别名下多渠道各自计价）。
- 在线支付已接入微信支付 Native、TRC20 USDT/USDC 与 ERC20 USDT/USDC；发票已支持开具/下载/作废（自包含可打印 HTML，非税控电子发票 PDF/OFD，也未自动发邮件），退款流程尚未实现（退款/调账可由管理员通过钱包调整或人工处理）。
- 账户体系已支持修改密码、忘记密码重置、邮箱验证（需 SMTP）、可选 TOTP 2FA（含恢复码）与管理员强制 2FA；登录异地/新设备提醒、恢复码重新生成尚未实现。
- 可观测性已提供可选鉴权的 `/metrics`、结构化访问日志、持久化 `request_logs` 检索、健康巡检指标与四类告警来源（网关 key 失效、健康巡检 key 失效、配额耗尽、上游 5xx 升高），支持 webhook 与邮件通知；告警本身仅在进程内存保留最近 200 条（重启清空），钉钉/企微专用通知模板尚未接入。
- 管理后台已提供 Web 界面（渠道 / 上游 API Key / 模型 / 模型分组 / 特殊折扣 / 用户管理 / 订单与发票 / 全局用量与 CSV 导出 / 持久化请求日志 / 健康巡检 / 告警 / 审计）；计费支持预扣结算与钱包流水，套餐支持在线自助购买（微信支付 Native / TRC20 USDT / USDC / ERC20 USDT / USDC）。`cn` 与 `global` 区域标识均已开放（仅写入区域属性，无区域功能裁剪）。

## 许可证

本项目以 [GNU Affero General Public License v3.0](LICENSE)（AGPL-3.0）发布，完整条款见根目录 [LICENSE](LICENSE) 文件。

- 你可以自由使用、修改和分发本软件，包括商用。
- 分发修改版，或修改后通过网络向用户提供服务时，必须按 AGPL-3.0 第 13 条向这些用户提供完整的对应源码（含你的修改），并保留原有版权与许可声明。
- 本软件按“现状”提供，不附带任何明示或暗示的担保。

## 更多背景

更多背景见 [docs/开源Token聚合平台选型与安全审计.md](docs/开源Token聚合平台选型与安全审计.md)、[docs/开发方案-v2-管理后台与平台渠道.md](docs/开发方案-v2-管理后台与平台渠道.md) 与 [docs/BYOK聚合平台-技术方案-v1.md](docs/BYOK聚合平台-技术方案-v1.md)（后两者中的 BYOK / 自定义端点 / 功能开关设计已被“上游 API Key 池是唯一供给”的新架构取代，仅作历史参考）。
