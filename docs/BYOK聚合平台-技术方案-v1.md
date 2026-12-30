# BYOK 免费模型聚合平台 · 技术方案 v1（定稿）

> **⚠️ 修订说明（2026-12-30，架构已变更）**：本文档描述的是早期 **BYOK（用户自带上游 key）** 方案，已被新架构取代。现行架构为：**所有用户只持有平台 API token（`ft_...`），平台上的所有模型都由系统管理员通过“渠道管理”接入上游资源并录入平台 key 池**；BYOK 相关的 `credentials`、`user_endpoints`、`user_deks`、`quota_windows` 表、三个功能开关、`platform_servable` 字段与自定义端点路由均已在迁移 `0008_drop_byok` 中移除。本文仅作历史设计参考，请以 `README.md` 与 `docs/开发方案-v2-管理后台与平台渠道.md` 中的平台模式为准。

> 输入前提（2026-12-29 确认）：BYOK（用户自带上游 key）· 公开注册 · 免费引流 + 增值 · 中国大陆 + 海外双区域（已有备案主体）· 技术栈由本方案选定 · 单人维护 · 接受 AGPL/GPL 义务
> 关联文档：`docs/开源Token聚合平台选型与安全审计.md`

---

## 1. 决策摘要

| 决策项 | 结论 |
|---|---|
| 产品形态 | BYOK 聚合网关：用户注册 → 绑定自己的免费 provider key → 获得统一 `/v1` endpoint 与看板 |
| 是否 fork 现有项目 | **不 fork**。以 MIT 项目（FreeLLMAPI / gpt-load）为参考吸收设计与目录，自研核心 |
| 后端 | **Go 1.27（最新稳定版）**，模块化单体，单二进制 + 内嵌前端 |
| 前端 | **TypeScript + React + Vite + Tailwind + shadcn/ui**（仅控制台，不进入数据面） |
| 数据库 | **PostgreSQL 17+**（pgx/v5 + sqlc + golang-migrate）；v1 不引入 Redis |
| 协议适配 | 只做 3 个协议适配器：OpenAI、Anthropic、Gemini；provider 差异用**声明式目录**表达 |
| 密钥保护 | 信封加密：KMS/环境 KEK → 每用户 DEK → AES-256-GCM 密文；AAD 绑定用户/凭据 ID |
| 部署 | 两个独立区域（`cn` / `global`），同一份代码两套配置；Docker + 托管 PostgreSQL + 云 KMS |
| 开源许可证 | 自有代码 **AGPL-3.0**，保留全部第三方声明；保留 CLA 以便未来双授权 |
| 商业化 | 卖**功能与规模**（key 数、模型数、日志保留、实时目录、自定义端点、团队、自托管授权），**不卖 token** |

---

## 2. 技术栈定稿与理由

| 层 | 选型 | 为什么适合"单人维护 + 网关" |
|---|---|---|
| 语言/运行时 | Go 1.27 | 单静态二进制、低内存、SSE 流式转发成熟；new-api / gpt-load / CLIProxyAPI 都是 Go，生态与排障资料多 |
| HTTP | `chi`（标准库兼容） | 轻、无魔法；中间件链清晰，方便逐层加限流/审计/脱敏 |
| 数据访问 | `pgx/v5` + `sqlc` | SQL 即源码，类型由 SQL 生成，避免 ORM 隐式查询和 N+1；审计 SQL 容易 |
| 迁移 | `golang-migrate` | SQL 迁移文件入库，CI 校验；分区表/约束能直接写 |
| 认证 | 自研会话（httpOnly cookie）+ `argon2id`；OAuth2（GitHub/Google/微信开放平台） | 会话可吊销、可列设备；不把 JWT 当会话用，避免"无法登出" |
| 前端 | React 19 + TS + Vite + Tailwind + shadcn/ui + TanStack Query + i18next | 与 FreeLLMAPI/new-api 同路线，组件现成；构建产物 `embed.FS` 打进二进制 |
| 限流/配额 | 进程内令牌桶 + PostgreSQL 原子计数（`INSERT … ON CONFLICT … WHERE`） | v1 少一个 Redis 依赖；计数以 DB 为准，规避"缓存覆盖配额"类漏洞 |
| 可观测 | `slog` JSON 日志 + Prometheus 指标 + 云日志（SLS/Loki）+ Sentry 类错误上报 | 一人能维护的最小组合 |
| CI | GitHub Actions：`go test -race`、`golangci-lint`、`govulncheck`、`sqlc diff`、前端构建、Trivy、syft SBOM | 把审计报告里的教训变成流水线门禁 |
| 部署 | Docker 镜像 + docker-compose（app + postgres）；区域化云资源 | 不引入 K8s/微服务，先把单机做到可水平加副本 |

**为什么不用 Python**：热路径是流式代理与协议转换，Python 的 GIL、依赖体积、部署一致性都更差；未来做数据分析再单独加脚本，不放进网关。
**为什么不做微服务**：单人维护下，网络调用、分布式事务、链路追踪都是净成本；模块化单体 + 两端口（公网 8080 / 控制面 127.0.0.1:8081）足够。

---

## 3. 为什么不 fork，以及借鉴清单

| 项目 | 为什么不当底座 | 吸收什么 |
|---|---|---|
| FreeLLMAPI（MIT） | 单用户 TypeScript/SQLite，没有租户模型；87 家适配器是 TS 代码，Go 侧无法直接复用 | 目录结构（provider/model/quota 元数据）、配额账本窗口设计、SSRF 校验 + 禁重定向、setup code 思路、日志脱敏用例 |
| New API（AGPL） | 模型是"运营商持有渠道 key 给用户发 token"，与 BYOK（用户自己的 key）相反；15 条公告；DB 里渠道 key 无应用层加密 | 控制台信息架构、套餐/额度/兑换码的产品思路、AGPL §7 署名合规写法 |
| gpt-load（MIT） | 渠道制、含订阅 OAuth 通道；v2 仍是 rc | Go 项目分层、AES-GCM 域分离密钥、凭据脱敏边界、SECURITY.md 写法 |
| OmniRoute / CLIProxyAPI / AIClient2API | 反检测/MITM/stealth、订阅 OAuth 池、RCE 前科或默认口令 | **不吸收**；只在目录里保留"哪些 provider 有免费额度"的情报价值 |

**许可证处理**：自有代码 AGPL-3.0；从 MIT 项目借鉴的代码片段保留版权与许可声明，写入 `NOTICE` / `THIRD_PARTY_NOTICES.md`；不复制 AGPL 项目代码（避免被其条款牵连），只借鉴产品思路。

---

## 4. 系统架构

```
                    ┌──────────────── 公网 :8080（数据面）────────────────┐
开发者 / SDK ──────▶│ Bearer flp_xxx → 鉴权 → 限流 → 请求体限制 → 解析模型   │
                    │        │                                              │
                    │        ▼                                              │
                    │   路由器：候选模型（用户凭据 × 目录模型 × 能力过滤）      │
                    │        │  RPM/RPD/TPM/TPD 预检 → 冷却/熔断跳过            │
                    │        ▼                                              │
                    │   解密凭据（请求作用域）→ 协议适配 → 出站防护 → 上游      │
                    │        │  429/5xx/超时（首字节前）→ 冷却 + 换下一个       │
                    │        ▼                                              │
                    │   SSE 协议转换 ← 用量提取 → usage_events（异步批写）      │
                    └───────────────────────────────────────────────────────┘
        │ 只读/写入自己的数据                        ▲ 用量、配额、凭据密文
        ▼                                            │
┌──────────── 控制面 127.0.0.1:8081（内网 / VPN）────────────┐
│ 注册登录 / OAuth / 2FA │ 凭据管理（增删改、测试、吊销）        │
│ 平台 token 管理        │ 模型偏好 / 降级顺序 / 用量看板        │
│ 套餐 / 订单 / 支付回调 │ 审计日志 / 运营后台（目录、ToS 标记）   │
└────────────────────────────────────────────────────────────┘
        │                         │                         │
        ▼                         ▼                         ▼
   PostgreSQL 17            KMS / KEK（环境变量）        目录源（内置种子 + 签名 feed）
   （业务库 + 密文）         仅内存持有，不入库              Ed25519 固定公钥校验
```

**模块目录（单仓库）**

```
cmd/gateway/main.go          # 唯一入口：加载配置 → 迁移检查 → 启动两个监听
internal/
  config/      # 环境变量解析与强校验（弱密钥/缺项直接拒绝启动）
  httpapi/     # 公网数据面 /v1/*
  console/     # 控制面 API /api/*
  auth/        # 注册、登录、OAuth、会话、TOTP
  vault/       # KEK/DEK 信封加密、轮换、AAD 绑定
  catalog/     # provider/model 目录、签名源、ToS 状态
  router/      # 选路、优先级、冷却、熔断
  upstream/    # openai / anthropic / gemini 三个协议适配器
  quota/       # 窗口计数、并发信号量、预扣与结算
  usage/       # 用量账本、日志脱敏、导出
  billing/     # 套餐、订单、支付回调（幂等）
  audit/       # 审计
  egress/      # 出站白名单、DNS 解析后 IP 校验、禁重定向
  admin/       # 运营后台
migrations/    # SQL 迁移
web/           # React 控制台（构建产物 embed）
```

---

## 5. 核心请求链路（BYOK 路由）

1. **接入**：`Authorization: Bearer flp_…` → 只按 SHA-256 哈希查 `api_tokens` → 校验未吊销/未过期 → 按 token/IP 限流 → 请求体大小与 `max_tokens` 上限检查。
2. **解析模型**：支持 `auto`（平台自动选路）、`provider/model`（指定）、`model-family`（同族降级）；候选 = 用户已启用且未吊销的凭据 × 目录中已启用模型，再按能力过滤（tools / vision / context window）。
3. **配额预检**：对每个候选的 `(credential_id, model_key)` 检查分钟/日窗口（RPM/RPD/TPM/TPD）与冷却状态；用 `INSERT … ON CONFLICT DO UPDATE … WHERE used < limit RETURNING` 原子占位；无返回行即跳过。再取用户级并发信号量。
4. **解密与适配**：解包用户 DEK → 解密该凭据 → 仅在本次请求作用域持有明文；按 provider 协议构造请求（OpenAI/Anthropic/Gemini），注入该 provider 需要的额外头或 body 字段（目录里的 `quirks`）。
5. **出站**：域名必须在目录 allowlist 内；DNS 解析后校验 IP（禁私网/回环/link-local/metadata/IPv6 映射）；禁止 3xx 跟随；连接/首字节/总时长/流空闲四类超时。
6. **失败处理**：首字节前遇到 429/5xx/超时 → 记冷却（指数退避，封顶）→ 尝试下一候选；401/403 → 标记凭据 `invalid` 并在看板提示用户重新填写；**首字节后不重试**，避免重复计费/半截响应。
7. **回写**：流式翻译回客户端协议；从末尾 usage 或本地估算得到 token 数 → 写 `usage_events`（异步批量）→ 结算预扣配额 → 响应头带 `x-request-id`、`x-provider`、`x-model`、`x-fallback-count`。

**目录（声明式，不写代码）**：`providers` 存协议、base_url、鉴权方式、ToS 状态；`models` 存模型 key、能力、上下文、免费额度规则（rpm/rpd/tpm/tpd）、优先级、`quirks`（额外头/路径/字段）。新增一家 OpenAI 兼容的免费 provider = 插两行数据 + 一次连通性测试，不发版。签名 feed（Ed25519 固定公钥）只更新目录数据，不携带可执行内容。

---

## 6. 数据模型（PostgreSQL 核心 DDL）

```sql
create extension if not exists citext;

create table users (
  id                bigint generated always as identity primary key,
  email             citext unique not null,
  email_verified_at timestamptz,
  password_hash     text,                         -- argon2id；纯 OAuth 用户为空
  display_name      text not null default '',
  role              text not null default 'user' check (role in ('user','admin')),
  status            text not null default 'active' check (status in ('active','suspended','deleted')),
  region            text not null default 'global' check (region in ('cn','global')),
  plan              text not null default 'free' check (plan in ('free','plus','pro','team')),
  created_at        timestamptz not null default now(),
  last_login_at     timestamptz
);

create table identities (
  id         bigint generated always as identity primary key,
  user_id    bigint not null references users(id) on delete cascade,
  provider   text not null,                        -- github / google / wechat
  subject    text not null,
  created_at timestamptz not null default now(),
  unique (provider, subject)
);

create table sessions (
  token_hash bytea primary key,                    -- 只存哈希
  user_id    bigint not null references users(id) on delete cascade,
  ip         inet,
  user_agent text,
  expires_at timestamptz not null,
  created_at timestamptz not null default now(),
  revoked_at timestamptz
);

create table user_deks (                           -- 每用户数据密钥（被 KEK 包裹）
  user_id     bigint primary key references users(id) on delete cascade,
  wrapped_dek bytea not null,
  kek_version int not null default 1,
  created_at  timestamptz not null default now(),
  rotated_at  timestamptz
);

create table providers (
  id             text primary key,                 -- groq / cerebras / gemini ...
  name           text not null,
  protocol       text not null check (protocol in ('openai','anthropic','gemini')),
  base_url       text not null,
  docs_url       text,
  tos_url        text,
  tos_status     text not null default 'caution' check (tos_status in ('allowed','caution','forbidden')),
  free_tier_note text,
  enabled        boolean not null default true,
  updated_at     timestamptz not null default now()
);

create table models (
  id             bigint generated always as identity primary key,
  provider_id    text not null references providers(id),
  model_key      text not null,
  display_name   text not null,
  capabilities   jsonb not null default '{}',      -- {chat,tools,vision,embedding}
  context_window int,
  is_free        boolean not null default true,
  quota          jsonb not null default '{}',      -- {rpm,rpd,tpm,tpd}
  quirks         jsonb not null default '{}',      -- 额外头/路径/字段
  priority       int not null default 100,
  enabled        boolean not null default true,
  unique (provider_id, model_key)
);

create table credentials (
  id               bigint generated always as identity primary key,
  user_id          bigint not null references users(id) on delete cascade,
  provider_id      text not null references providers(id),
  label            text not null default '',
  key_ciphertext   bytea not null,                 -- AES-256-GCM，AAD=user_id|credential_id|provider_id
  key_nonce        bytea not null,
  key_fingerprint  bytea not null,                 -- HMAC，用于判重，不可逆
  key_hint         text not null default '',       -- 仅末 4 位，供 UI 展示
  status           text not null default 'unknown' check (status in ('unknown','ok','invalid','rate_limited','revoked')),
  enabled          boolean not null default true,
  last_checked_at  timestamptz,
  last_error_code  text,
  created_at       timestamptz not null default now(),
  revoked_at       timestamptz,
  unique (user_id, key_fingerprint)
);

create table model_preferences (
  user_id  bigint not null references users(id) on delete cascade,
  model_id bigint not null references models(id) on delete cascade,
  enabled  boolean not null default true,
  priority int not null default 100,
  primary key (user_id, model_id)
);

create table api_tokens (
  id           bigint generated always as identity primary key,
  user_id      bigint not null references users(id) on delete cascade,
  name         text not null,
  token_prefix text not null,                      -- flp_ab12… 仅用于识别
  token_hash   bytea unique not null,              -- SHA-256
  rpm_limit    int,
  daily_limit  int,
  expires_at   timestamptz,
  last_used_at timestamptz,
  revoked_at   timestamptz,
  created_at   timestamptz not null default now()
);

create table quota_windows (
  credential_id bigint not null references credentials(id) on delete cascade,
  model_key     text not null,
  window_kind   text not null check (window_kind in ('minute','day')),
  window_start  timestamptz not null,
  requests      int not null default 0,
  input_tokens  bigint not null default 0,
  output_tokens bigint not null default 0,
  primary key (credential_id, model_key, window_kind, window_start)
);

create table usage_events (
  id            bigint generated always as identity,
  user_id       bigint not null,
  api_token_id  bigint,
  credential_id bigint,
  provider_id   text not null,
  model_key     text not null,
  request_id    uuid not null,
  input_tokens  int not null default 0,
  output_tokens int not null default 0,
  latency_ms    int not null default 0,
  status        text not null,                     -- ok / rate_limited / upstream_error / invalid_key / aborted
  error_code    text,
  created_at    timestamptz not null default now(),
  primary key (id, created_at)
) partition by range (created_at);                 -- 按月建分区，按套餐保留期 drop

create table payment_events (                      -- 支付回调幂等表
  id           bigint generated always as identity primary key,
  provider     text not null,                      -- stripe / alipay / wechat
  event_id     text not null,
  event_type   text not null,
  payload      jsonb not null,
  processed_at timestamptz,
  unique (provider, event_id)
);

create table audit_logs (
  id            bigint generated always as identity primary key,
  actor_user_id bigint,
  action        text not null,
  target_type   text,
  target_id     text,
  ip            inet,
  metadata      jsonb not null default '{}',
  created_at    timestamptz not null default now()
);
```

**原子占位示例（配额的核心）**

```sql
insert into quota_windows (credential_id, model_key, window_kind, window_start, requests)
values ($1, $2, 'minute', date_trunc('minute', now()), 1)
on conflict (credential_id, model_key, window_kind, window_start)
do update set requests = quota_windows.requests + 1
where quota_windows.requests < $3
returning requests;
-- 无返回行 = 该窗口已满，路由跳过此候选
```

Token 维度采用"预扣 + 结算"：按 `估算输入 + max_tokens` 预占 TPM/TPD，响应结束用真实 usage 回补差额；进程重启不丢账（以 DB 为准）。

---

## 7. 密钥库设计（最高价值资产）

- **三层结构**：KMS 根密钥（阿里云 KMS / AWS KMS，或自托管时由 `ENCRYPTION_KEY` 提供 KEK）→ 每用户 DEK（随机 32 字节，KEK 包裹后存 `user_deks`）→ 每条凭据密文（AES-256-GCM，随机 12 字节 nonce）。
- **AAD 绑定**：`user_id || credential_id || provider_id` 作为附加认证数据，密文被挪到别的用户/凭据行会解密失败，防"密文调包"。
- **KEK 永不入库**：启动时从 KMS/环境解密到内存；配置校验拒绝短密钥、默认值和示例值（直接退出）。
- **轮换**：`kek_version` 标记；后台任务用新 KEK 重包裹所有 DEK；凭据密文无需重写。提供 `gateway vault rotate` 子命令。
- **最小暴露**：解密只在请求作用域进行，明文不落日志、不进错误信息、不进 panic 栈；全局脱敏中间件按 provider 的 token 形态（`gsk_`、`sk-`、`AIza…` 等）做兜底替换；`key_hint` 只展示末 4 位。
- **判重**：`key_fingerprint = HMAC(fingerprint_key, provider_id || key)`，同用户重复添加直接拒绝。
- **备份**：数据库备份加密；KEK 与备份分开保管；每季度做一次恢复演练（只有密文没有 KEK = 全部不可用）。
- **纵深**：二期可把 `user_deks` 与 `credentials` 放进独立 schema，只授予网关进程专用 DB 角色读取；应用层加密是主防线，不是唯一防线。

---

## 8. 安全基线清单（逐条对应审计教训）

| # | 控制项 | 做法 | 对应教训 |
|---|---|---|---|
| 1 | 无默认口令 | 不预置管理员；`gateway admin create` 仅在服务器本机可执行，或用一次性 bootstrap token；控制面默认 `127.0.0.1:8081`；弱 `ENCRYPTION_KEY`/`AUTH_KEY` 拒绝启动 | one-api `123456`、New API compose、AIClient2API `admin123` |
| 2 | 账号安全 | argon2id；邮箱验证；登录限流 + 失败锁定；会话轮换与设备列表；OAuth state+PKCE；TOTP 可选 | 账号接管 |
| 3 | 注册防滥用 | Turnstile/极验；一次性邮箱黑名单；IP/ASN 注册配额；新账号限制（不可用自定义端点、更低 RPM） | 公开注册被刷 |
| 4 | SSRF | 默认只允许目录内域名；自定义端点仅付费可用，且解析后校验 IP、禁 3xx、仅 80/443、出站网络层再封 `169.254.169.254` | New API `0.0.0.0` 绕过、Bifrost base_url SSRF |
| 5 | 租户隔离 | 所有仓储方法强制带 `user_id`；跨租户访问集成测试；二期加 PostgreSQL RLS | gpt-load 跨 key 资源越权 |
| 6 | 计费正确性 | 金额用 int64 最小单位；`CHECK (amount >= 0)`；账本只追加；客户端不传金额；webhook 签名必须非空 + 时间窗 + 幂等表 | New API 整数溢出、Stripe 空 secret 绕过 |
| 7 | 资源上限 | 请求体 1MB（JSON）/20MB（音频）；`max_tokens` 上限；解压上限；SSE 空闲超时；每用户并发信号量；头部大小与慢请求超时 | CLIProxyAPI zstd 解压 DoS、慢请求耗尽 fd |
| 8 | 日志脱敏 | 结构化日志；永不记录 Authorization/上游 key/完整 prompt；错误映射不回显请求头；调试日志 opt-in + 保留期 | AIClient2API 日志泄露 key、gpt-load 明文 AUTH_KEY |
| 9 | 供应链 | 锁依赖；CI 跑 `govulncheck` + Trivy + SBOM；目录 feed 只当数据且验签；不自动执行远端内容 | LiteLLM 1.107.0 投毒、FreeLLMAPI 远端目录 |
| 10 | 管理面 | 独立端口 + IP allowlist/VPN；独立会话受众；所有操作写审计；导出限流 | 管理接口公网暴露 |
| 11 | 上游异常 | 每 provider 熔断；429 冷却指数退避；401/403 标记凭据失效并通知；首字节后不重试 | 免费额度波动 |
| 12 | 隐私 | 默认不存 prompt/completion；可选调试日志 7 天自动删；用户可导出/删除数据 | PIPL/GDPR |

---

## 9. 免费 / 增值分层（卖功能，不卖 token）

| 能力 | Free | Plus（¥29/月 或 $4.99） | Pro（¥99/月 或 $14.99） | Team / Enterprise |
|---|---|---|---|---|
| 上游凭据数 | 3 | 20 | 100 | 不限（组织共享池） |
| 可用模型 | 社区目录（延迟更新） | 全部 + 实时目录 | 全部 + 实时目录 | 全部 + 私有目录 |
| 请求上限 | 500/日、3 RPM | 5,000/日、30 RPM | 50,000/日、120 RPM | 合同约定 |
| 用量历史 | 7 天 | 30 天 | 90 天 | 1 年 + 导出 |
| 平台 token 数 | 1 | 5 | 20 | 不限 |
| 自定义 OpenAI 兼容端点 | — | ✓ | ✓ | ✓ |
| 降级链 / 优先级配置 | 基础 | ✓ | ✓ | ✓ |
| Webhook / 告警 | — | — | ✓ | ✓ |
| 成员与权限 | — | — | — | 组织共享凭据池（成员可用不可见）、SSO、审计导出 |
| 支持 | 社区 | 邮件 | 优先邮件 | 专属 + 自托管授权 |

- 免费层给足"能跑起来"的体验（BYOK 模式下平台边际成本只有带宽和 CPU），付费点放在规模、团队、可观测与合规。
- **不卖 token、不做平台代持免费 key 的转售**，避免被认定为转售上游服务。
- 组织共享池：凭据归属组织，成员调用时由网关注解密，明文永不下发；配合组织级配额与审计。

---

## 10. 合规与双区域部署

- **两个独立部署**：`cn`（中国大陆：ICP 备案 + 按需完成生成式 AI 服务备案/安全评估；数据存境内；支付宝/微信支付；手机号或邮箱注册）与 `global`（GDPR/CCPA；Stripe 或 Paddle 作为 MoR；邮箱 + OAuth 注册）。同一代码库，不同配置与目录子集。
- **跨境告知**：BYOK 下用户的 key 与 prompt 会发往所选 provider（多为海外）。隐私政策需明示接收方类别、目的、数据类型，并取得单独同意（PIPL 第 39 条）；日志与密钥密文留在用户所属区域。
- **ToS 治理**：`providers.tos_status` 三态；`forbidden` 不出现在公开目录；`caution` 在添加凭据页展示条款链接与风险提示；不接入订阅 OAuth 池、不做 TLS 指纹伪装、不绕过限流。
- **内容安全**：`cn` 区域在网关加可插拔审核钩子（输入/输出，阿里云内容安全/腾讯云天御），命中记录与申诉通道；`global` 区域按 AUP 处理滥用举报。
- **公平使用**：明确"免费额度由上游决定、可能随时变化/终止"；禁止转卖、共享账号、批量注册；违规封禁与数据保留策略写入条款。
- **主体与协议**：用户协议、隐私政策、AUP、Cookie 说明、DPA（Team/Enterprise）、子处理者清单。

---

## 11. MVP 范围与里程碑（单人）

**MVP（约 4–6 周，先跑通闭环）**

1. 仓库骨架、配置强校验、迁移、CI 门禁。
2. 注册/登录/OAuth/会话/Turnstile；控制台壳。
3. 目录种子：Top 10 免费 provider、约 40 个模型（含 ToS 标记与配额规则）。
4. 密钥库 + 凭据 CRUD + 连通性测试 + 脱敏。
5. `/v1/models`、`/v1/chat/completions`（流式/非流式）、OpenAI 适配器、路由与冷却、用量账本、配额窗口。
6. 平台 token、限流、看板（用量/凭据/模型）、运营后台、审计、出站防护。
7. 部署（Docker + 托管 PG + KMS）、法律页面、监控告警、压测；邀请制内测。

**二期（+4–6 周）**：Anthropic / Gemini 适配器；计费与套餐（Stripe + 支付宝/微信）；自定义端点（SSRF 硬化）；实时目录签名 feed；i18n 与邮件体系。

**三期**：组织共享池、Webhook、SSO、公开目录 API、自托管商业授权。

---

## 12. 非目标（明确不做）

- 不做订阅 OAuth 池（Claude Code / Codex / Gemini CLI / Kiro 等）与任何形式的额度绕过。
- 不做平台代持上游 key 的对外发 token（v1）；如未来要做，只接允许转售/合作的 provider 或自托管模型，单独评估。
- 不做 MITM 流量检查、TLS 指纹伪装、反 bot 检测。
- v1 不上 K8s、不上多活、不拆微服务、不做移动端。

---

## 13. 下一步

1. 你确认本方案（尤其：Go + React、PostgreSQL、AGPL-3.0、免费/增值分层）。
2. 我按第 4 节目录搭出仓库骨架：配置、迁移、认证、密钥库、目录种子、`/v1/chat/completions` 最小闭环，并附本地 docker-compose。
3. 先接 3 家 provider（如 Groq / Cerebras / OpenRouter）跑通真实流式请求，再扩目录。
