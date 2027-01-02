# FreeToken 安全审计报告

- **审计基线**：提交 `f599ddb`（main）；**修复状态更新（2027-01-02）**：高危 F-1、F-2 与中危 F-3～F-7 已修复并提交推送（commit `3f5f60d`，CI 通过，详见第 7 节）；低危 F-8～F-17 及 F-12 的 TOTP secret 加密存储也已于 2027-01-02 全部加固完成并通过回归测试（详见第 8 节）。至此 **F-1～F-17 全部闭环**。
- **审计日期**：2027-01-01
- **审计范围**：全量 Go 后端（cmd / internal / migrations）、前端控制台（web/dist/index.html）、部署文件（Dockerfile / docker-compose.yml）
- **审计方法**：逐文件人工源码审读 + 调用链追踪 + 单元测试（`go test` 安全相关包全部通过）+ `go vet ./...`（无告警）
- **审计性质**：静态代码审计。未对运行中实例做渗透测试；所有结论基于源码调用链核对。

## 1. 结论摘要

系统整体安全设计**高于同类项目平均水平**：密钥信封加密、密码与令牌哈希化、SQL 参数化、CSRF/Origin 校验、出站 SSRF 防护、支付事务幂等、资源归属校验等基础能力完整。

本次审计**未发现可远程直接利用的高危入侵漏洞**（无 SQL 注入、无 XSS、无认证绕过、无 SSRF）。

但发现 **1 项高危资金安全缺陷**（跨免费/付费候选故障转移时的计费不一致）、**4 项中危缺陷**（链上支付确认、金额分配竞态、管理员 2FA 会话绑定、2FA 尝试计数竞态），以及若干低危加固项。**建议在正式收费运营前优先修复高危项与资金相关中危项。**

> **后续修复结论（2027-01-02）**：**P0（F-1、F-2）、P1（F-3～F-7）与全部低危加固项（F-8～F-17 及 F-12 secret 加密）均已修复并验证通过**，报告中所有 F 编号发现均已闭环。F-13 按报告建议的最低口径（生产启动告警 + 文档明确边界）落地，未引入外部 Redis 依赖；F-15 保留平台既定的 `attempts` 诊断契约（429 仍返回 provider、key 尾号提示与错误码），但对透传内容做了密钥/token 模式脱敏。

## 2. 风险总览

| # | 等级 | 问题 | 位置 | 修复状态 |
|---|------|------|------|----------|
| F-1 | **高** | 故障转移后钱包预冻结与最终计费候选不一致 | `internal/gateway/gateway.go:443-461, 742-755` | **已修复（P0）** |
| F-2 | **高** | 计费结算/释放/记账错误被静默忽略；异常冻结仅启动时回收 | `gateway.go:749,752,771`；`cmd/freetoken/main.go:115` | **已修复（P0）** |
| F-3 | 中 | 加密支付未校验区块确认数/finality | `internal/payments/crypto.go:97-131, 198-233` | **已修复（P1）** |
| F-4 | 中 | 加密订单金额尾数分配存在并发竞态，数据库无唯一约束 | `internal/payments/payments.go:290-308`；`migrations/0013` | **已修复（P1）** |
| F-5 | 中 | 管理员强制 2FA 未绑定会话实际认证方式 | `internal/console/admin.go:37` | **已修复（P1）** |
| F-6 | 中 | 2FA challenge 尝试次数读写非原子，可并发绕过 | `internal/console/accounts.go:407-443`；`internal/store/accounts.go:157-171` | **已修复（P1）** |
| F-7 | 中 | 禁用 2FA 仅验证密码；启用 2FA 无独立尝试限流 | `internal/console/accounts.go:323, 352-382` | **已修复（P1）** |
| F-8 | 低 | CSV 导出未中和电子表格公式 | `internal/console/p1p2.go:23-33` | **已加固（P2）** |
| F-9 | 低 | 公共数据面 `RealIP` 无条件信任 XFF，日志 IP 可伪造 | `internal/httpapi/httpapi.go:63-64` | **已加固（P2）** |
| F-10 | 低 | 缺少 CSP / HSTS 响应头 | `internal/console/server.go:198-205` | **已加固（P2）** |
| F-11 | 低 | 请求日志丢弃/写库失败不可观测 | `internal/requestlog/requestlog.go:37-49` | **已加固（P2）** |
| F-12 | 低 | TOTP secret 明文落库；已用时间步未防重放 | `internal/store/accounts.go:96-98`；`internal/auth/totp.go:56-71` | **已修复（时间步防重放随 F-7 完成；secret 加密随 P2 完成）** |
| F-13 | 低 | 限流为进程内 IP 维度，多实例不共享 | `internal/ratelimit/ratelimit.go` | **已说明边界并告警（按报告最低口径）** |
| F-14 | 低 | `FREETOKEN_DEBUG_SSE=1` 将上游内容写入本地 0644 文件 | `internal/httpapi/httpapi.go:431-434` | **已加固（P2）** |
| F-15 | 低 | 上游错误详情仅做截断，直接透传给终端用户 | `internal/gateway/gateway.go:577-614` | **已加固：密钥模式脱敏（保留 attempts 诊断契约）** |
| F-16 | 低 | 流式请求使用原始请求 context，无独立上游超时 | `internal/gateway/gateway.go`（chat.Stream 分支） | **已加固：上游读空闲超时** |
| F-17 | 低 | 告警 cooldown map 无清理，长期运行缓慢增长 | `internal/alerts/alerts.go:47, 90-94` | **已加固：周期清理过期项** |

## 3. 详细发现

### F-1（高）故障转移后钱包预冻结与最终计费候选不一致

**位置**：`internal/gateway/gateway.go`

**机制**：`execute()` 中钱包预冻结（`HoldWallet`）只在首个实际尝试的候选分支内执行（`if !walletHeld && !cand.Pricing.Free()`，且整个分支被 `!userPlatformConsumed` 包裹）。后续候选用于故障转移，不会再次进入该分支。而 `Finish()` 按最终成功候选的价格计算成本，且只在 `o.WalletHeld` 为真时结算。

**触发条件与影响**：
- **免费在前、付费在后成功**：首候选为免费模型（不冻结），故障转移到付费候选并成功 → `WalletHeld=false`，`Finish` 计算出成本但不扣款。**平台为其垫付上游费用，形成真实资金损失**。模型别名（public_id）或 `auto` 路由下免费/付费候选共存时即可触发。
- **付费在前、免费在后成功**：首候选付费（冻结成功），故障转移到免费候选成功 → `Finish` 进入免费分支，既不结算也不释放 hold，资金**残留冻结**直到 stale hold 回收（当前仅进程启动时执行，见 F-2）。

**修复建议**：将钱包 hold 与"最终成功候选"解耦——要么在确定成功候选后于 `Finish` 内按需补冻结/补扣款，要么在故障转移时对候选价格变化做 release + re-hold。同时补充跨免费/付费候选的 e2e 计费测试。

### F-2（高）计费错误被静默忽略

**位置**：`internal/gateway/gateway.go:749, 752, 771`；`cmd/freetoken/main.go:115`

**机制**：`Finish()` 中 `ReleaseHold`、`SettleWallet`、`InsertUsageEvent` 的返回错误均被 `_ =` 丢弃。数据库瞬时故障时：用户可能被扣款但无 ledger 记录，或 hold 未释放且无任何告警。`ReleaseStaleHolds` 只在进程启动时执行一次，长时间运行的实例中残留冻结不会被回收。

**修复建议**：结算/释放失败至少记录 error 日志并递增指标、触发告警；将 stale hold 回收改为周期性后台任务（如每 5-10 分钟）；对结算路径引入有限重试。

### F-3（中）加密支付未校验区块确认数

**位置**：`internal/payments/crypto.go`

**机制**：TRC20 与 ERC20 均通过浏览器 API 按（合约、收款地址、精确金额、时间窗口）匹配转账即标记订单已付。未读取确认数（TRON）或区块深度/finality（Ethereum）。链重组或双花攻击下，套餐可能在交易被回滚前已激活。另外 TRC20 检查依赖查询参数 `contract_address` 过滤，响应中的 `TokenInfo.Address` 未与预期合约二次比对。

**修复建议**：引入最低确认数门槛（TRON ≥ 19 个确认，ERC20 可配置 N 个区块或等待 finalize）；TRC20 响应内校验 `token_info.address`。在确认数不足时保持订单 pending 继续轮询。

### F-4（中）加密订单金额分配竞态

**位置**：`internal/payments/payments.go:290-308`；`migrations/0013_payments.up.sql`

**机制**：`nextCryptoAmount` 先查询近期已用金额（`RecentCryptoAmounts`），在内存中选择未占用金额，随后才 `CreatePaymentOrder`。两个并发下单可能选到同一金额。`tx_hash` 唯一索引可防止一笔链上转账结算两单，但会造成其中一单无法自动匹配（用户已付款却需人工处理）。

**修复建议**：为 `(provider, pay_address, crypto_amount)` 建 partial unique index（`where status='pending'`），插入冲突时重试选择下一个金额；或引入数据库序列/咨询锁做金额预留。

### F-5（中）管理员强制 2FA 未绑定会话认证方式

**位置**：`internal/console/admin.go:37`

**机制**：`requireAdmin` 只检查用户当前记录的 `TOTPEnabled`，session 本身不记录"该会话登录时是否完成过 2FA"。管理员启用 2FA 之前签发的旧 session（纯密码登录），在启用 2FA 后仍被强制 2FA 中间件放行。若管理员在遭受凭据泄露后启用 2FA 以止损，攻击者持有的旧 session 依然有效。

**修复建议**：session 增加 `auth_method` / `totp_verified_at` 字段；`requireAdmin` 在 `AdminRequire2FA` 开启时同时要求当前 session 记录了 2FA 完成；启用 2FA 时吊销该用户其他所有 session（当前 `EnableTOTP` 未吊销 session）。

### F-6（中）2FA challenge 尝试计数竞态

**位置**：`internal/console/accounts.go:407-443`；`internal/store/accounts.go:157-171`

**机制**：challenge 的读取（含 `Attempts` 检查）与递增是分离的非原子操作。攻击者持有效 challenge（已知密码）并发提交多个猜测时，多个请求可同时通过 `Attempts < 5` 检查。IP 级 30 次/15 分钟限流仍存在，单 IP 下实际可猜测次数被放大但仍有上限。

**修复建议**：将计数检查与递增合并为单条条件更新（`update ... set attempts = attempts + 1 where token_hash = $1 and attempts < 5 returning ...`），或在读取时 `for update` 加行锁。

### F-7（中）2FA 禁用保护不足

**位置**：`internal/console/accounts.go:323, 352-382`

**机制**：禁用 2FA 仅验证密码，不要求当前 TOTP 码。若密码已泄露，攻击者可直接关闭 2FA 再登录。启用 2FA 的验证码确认无独立按用户维度的尝试限流（仅靠 IP 限流），且 TOTP 验证未记录已使用的时间步，同一验证码在 30-90 秒窗口内可跨 challenge 重放。

**修复建议**：禁用 2FA 要求密码 + 当前 TOTP（或恢复码）；为 `/2fa/enable` 增加按用户限流；记录最近成功的时间步并拒绝重放。

### F-8 至 F-17（低危加固项）

- **F-8 CSV 公式注入**：`writeCSV` 未对以 `=`、`+`、`-`、`@` 开头的单元格加引号或前缀处理。管理员导出含用户可控字段（邮箱等），在 Excel 打开时可能执行公式。修复：对危险前缀单元格前置 `'`。
- **F-9 日志 IP 可伪造**：数据面 `middleware.RealIP` 无条件改写 `RemoteAddr`，访问日志却以 `trustProxy=false` 调用 `ClientIP`。公共请求日志中的 IP 可被 `X-Forwarded-For` 伪造，影响审计取证。修复：数据面与控制面统一按 `TrustProxy` 配置处理，或移除 `RealIP`。
- **F-10 CSP/HSTS 缺失**：仅有 `X-Content-Type-Options`/`X-Frame-Options`/`Referrer-Policy`。建议控制面增加 `Content-Security-Policy`（前端为单文件内联脚本，可用 nonce 或 hash），生产 HTTPS 部署加 `Strict-Transport-Security`。
- **F-11 日志丢弃不可观测**：`requestlog.Writer` 队列满或批量写库失败时丢日志，`Dropped()` 未导出为指标。修复：导出 `freetoken_request_logs_dropped_total` 指标并接入告警。
- **F-12 TOTP 存储**：secret 明文落库。建议用主密钥派生子密钥加密存储（项目已有 vault 基础设施）。**注**：已用时间步防重放已在本次随 F-7 完成（`users.last_totp_step` + `ClaimTOTPStep`）。
- **F-13 限流**：进程内固定窗口、IP 维度。多实例部署下不共享，且分布式猜密码不受单实例限流约束。建议生产引入 Redis 或至少告警说明该边界。
- **F-14 调试 dump**：`FREETOKEN_DEBUG_SSE=1` 会把上游流内容写入 `.workbuddy-ai/tmp/sse_dump_latest.txt`（0644）。生产环境必须保持关闭；建议在 `production` 环境强制忽略该开关。
- **F-15 上游错误透传**：`sanitizeUpstreamMessage` 仅做 JSON message 提取、空白折叠与 240 字符截断，无密钥模式脱敏。建议终端用户只返回通用错误 + request_id，详细上游信息保留在管理端 attempts。
- **F-16 流式超时**：`chat.Stream` 分支使用原始请求 context 调用上游，无独立上游超时，慢速上游可长期占用连接。建议对流式也套用 `upstreamTimeout`（或专门的流空闲超时）。
- **F-17 告警 cooldown map**：`alerts.Service.cooldown` 只增不清理。规则+标签组合长期运行下缓慢增长，建议定期清理过期条目。

## 4. 已核对的安全设计与已排除疑点

以下项目经逐行核对确认**不存在问题**，记录以免后续重复排查：

| 领域 | 结论 |
|------|------|
| SQL 注入 | 全部动态 SQL（`request_logs.go`、`usage_admin.go`、`users_admin.go`、`exports.go`、`payments.go` 等）仅拼接代码内静态片段与 `$n` 占位符，用户输入一律经 pgx 参数绑定。**未发现注入点**。 |
| 敏感字段泄漏 | `User.PasswordHash`、`User.TOTPSecret`、`APIToken.TokenHash`、上游 Key 密文/nonce/指纹均为 `json:"-"`，API 响应不泄漏。 |
| 密码与令牌存储 | argon2id（64 MiB, t=1, p=4）；session/API token/email token/2FA challenge/恢复码均只存哈希；token 使用 24/32 字节加密随机数。 |
| 上游 Key 保护 | AES-256-GCM 信封加密，AAD 绑定 `keyID|providerID`，域分离派生子密钥；主密钥不落库。 |
| 认证与会话 | `sessionAuth` 每请求实时查库（吊销/过期/用户状态即时生效）；Cookie `HttpOnly + SameSite=Lax + Secure（生产强制）`；密码重置吊销全部 session。 |
| CSRF | 写操作强制 `X-Requested-With: freetoken` + Origin 校验，跨站表单无法伪造。 |
| 授权 | 所有 `/api/admin/*` 统一经 `requireAdmin`；用户资源（订单/发票/token）均做 ownership 校验；管理员不能自我停权/降级，且保护最后一名活跃 admin。 |
| SSRF / 出站 | 渠道域名 allowlist、强制 HTTPS、禁 URL 内嵌凭据、禁重定向、DNS 解析后拦截 loopback/private/link-local/metadata/CGNAT/NAT64/6to4。配置代理时边界转移属预期行为且已文档化。 |
| 支付（微信） | v3 RSA-SHA256 请求签名、AES-GCM 回调解密、主动查单二次确认、金额核对；`MarkPaymentOrderPaid` 事务内 `status='pending'` 条件更新保证幂等。 |
| 前端 XSS | 单文件控制台的 DOM helper 一律 `textContent`/`createTextNode` 渲染动态文本，属性为静态字面量；`javascript:void(0)` 仅用于纯前端页签切换。未发现 `innerHTML`/`eval` 类危险 API。**未发现可利用 XSS**。 |
| 邮件头注入 | `mailer.Send` 对收件人/主题/发件人剥离 CR/LF；SMTP 支持 STARTTLS/SSL，TLS 最低 1.2。 |
| 邮箱枚举 | 忘记密码响应统一，不因账号存在与否返回差异。 |
| 发票 HTML 注入 | 所有用户可控字段经 `html.EscapeString`。 |
| 容器与配置 | distroless static + nonroot；生产强制强主密钥、Secure Cookie、控制面默认 loopback、禁私网出站；弱配置启动即 fatal。 |

## 5. 修复优先级建议

**上线收费前必须完成（P0）**：✅ 已全部完成
1. ~~F-1 计费候选一致性（含跨免费/付费候选的回归测试）~~ — 已修复
2. ~~F-2 结算错误处理 + stale hold 周期回收~~ — 已修复
3. ~~F-3 链上确认数校验（若开放加密收款）~~ — 已修复（本次按 F-3 归属 P1 一并完成）

**尽快完成（P1）**：✅ 已全部完成
4. ~~F-4 金额分配唯一约束~~ — 已修复
5. ~~F-5 会话级 2FA 绑定（含启用 2FA 时吊销旧 session）~~ — 已修复
6. ~~F-6 challenge 计数原子化~~ — 已修复
7. ~~F-7 禁用 2FA 要求 TOTP~~ — 已修复

**例行加固（P2）**：✅ 已全部完成（F-8～F-17 及 F-12 的 TOTP secret 加密存储，详见第 8 节）。

## 6. 审计方法与局限

- 本次为**静态源码审计**：逐文件阅读了 `cmd/`、`internal/` 全部 81 个 Go 文件中的安全相关路径、全部 15 个迁移文件、前端单文件应用与部署文件，并对网关、支付、钱包、认证四条核心调用链做了端到端追踪。
- 运行验证：安全相关包单测（auth/config/egress/gateway/vault）全部通过；`go vet ./...` 无告警。注意 `internal/payments` 与 `internal/ratelimit` **没有单元测试**，F-3/F-4/F-6 所在路径缺乏测试覆盖，建议修复时一并补齐。
- 未覆盖范围：运行时渗透测试、依赖 CVE 扫描（建议 CI 增加 `govulncheck`）、PostgreSQL/网络层加固评估、上游供应商自身风险。
- 本报告基于提交 `f599ddb`；后续代码变更需对相关章节做增量复核。第 7 节为修复后的增量复核记录。

## 7. P0 / P1 修复实施与验证记录（2027-01-01）

所有改动包含数据库迁移 `migrations/0016_security_hardening.up.sql` / `.down.sql`，后端、内嵌控制台前端与 README 中英文档已同步。

### 7.1 逐项修复方案

- **F-1（高）故障转移计费一致性** — `internal/gateway/gateway.go`、`internal/store/wallet.go`
  - 移除「仅首候选执行 hold」逻辑，改为**每次实际调用上游前按当前候选价格原子对账钱包冻结**：新增 `AdjustWalletHold(ctx, requestID, userID, targetMicro)`，在单事务内对 hold 行 `FOR UPDATE`（锁顺序统一先 `wallet_holds` 后 `user_wallets`，与 `SettleWallet` 一致）计算差额并多退少补；目标为 0（免费候选）直接释放旧 hold，付费候选最小冻结 1 micro。
  - 某付费候选余额不足只记录该候选 `insufficient_balance` 并 `continue` 跳过，不再全局阻断后续更便宜或免费候选；仅当所有候选都未能服务且存在余额不足时才返回 402。
  - 旧 `HoldWallet` 统一委托 `AdjustWalletHold`，顺带消除了旧实现「先扣余额再 `on conflict do nothing`」在同 request_id 重复 hold 时多扣余额的隐患。
  - `Finish` 免费分支兜底释放任何残留 hold；付费失败且无 usage 时全额释放。
- **F-2（高）结算错误静默忽略与冻结回收** — `internal/gateway/gateway.go`、`internal/metrics/metrics.go`、`cmd/freetoken/main.go`、`migrations/0016_security_hardening.up.sql`
  - `Finish` 改为返回 `error`，`SettleWallet` / `ReleaseHold` / `InsertUsageEvent`（以及 `recordFailure` 失败记账）通过 `billingRetry` 最多重试 3 次（50ms/100ms 线性退避），重试后仍失败通过 `reportBillingError` 输出 `slog.Error` 结构化日志并递增新指标 `freetoken_billing_errors_total{op}`；配额输出 token 累加错误也会记 `Warn` 日志。
  - `SettleWallet` 遇到 `ErrNotFound`（hold 不存在或前次重试已提交）时调用幂等直扣兜底 `ChargeWallet`：按 `(request_id, kind='consume')` 判断已扣则直接返回，否则扣减余额与累加 `total_spent_micro` 并写 consume ledger。配合数据库部分唯一索引 `wallet_ledger_consume_request_key on wallet_ledger(request_id) where kind = 'consume'`，彻底防止同一请求重复扣费。
  - `ReleaseHold` 将 `ErrNotFound` 视为已释放（幂等成功），客户端断连、上游失败 defer 释放也走带重试的 `releaseHoldRetry`。
  - `main.go` 接入 `gw.SetLogger(logger)`，并启动后台周期任务：**每 10 分钟回收创建超过 2 小时的 `wallet_holds`**（阈值大于普通长流式请求时长，避免误释放活跃请求；启动时的 15 分钟崩溃恢复保留）。
- **F-3（中）链上确认数与合约校验** — `internal/config/config.go`、`internal/payments/crypto.go`
  - 新增配置 `FREETOKEN_CRYPTO_TRC20_CONFIRMATIONS`（默认 `19`）与 `FREETOKEN_CRYPTO_ERC20_CONFIRMATIONS`（默认 `12`），取值 0–100000（仅本地开发/测试建议设 0 关闭），带非法值拒绝单测。
  - TRC20：逐条核对返回记录 `token_info.address == cryptoContract(order.Provider)` 与 decimals；候选金额匹配后通过 `POST /wallet/getnowblock`（每次查单惰性只拉一次最新块高）与 `POST /wallet/gettransactioninfobyid` 获取 `blockNumber` 与 `receipt.result`。非空且非 `SUCCESS` 的合约执行结果直接跳过；`确认数 = nowBlock - blockNumber + 1` 未达阈值保持 `pending`。
  - ERC20：解析 `blockNumber`（支持十进制或 `0x` hex）并惰性查询一次 `module=proxy&action=eth_blockNumber` 计算确认数（无块号时回退解析 `confirmations` 字段），不足阈值或无法确认块高时保持 `pending`。
- **F-4（中）金额分配并发竞态** — `internal/payments/payments.go`、`migrations/0016_security_hardening.up.sql`
  - 新增部分唯一索引 `payment_orders_pending_crypto_amount_key on payment_orders(provider, pay_address, crypto_amount) where status = 'pending' and crypto_amount <> ''`（迁移先将历史重复 pending 加密订单中较旧的置为 `expired`，避免建索引失败）。
  - `CreateOrder` 加密分支先取一次 `RecentCryptoAmounts` 快照，在最多 16 次循环内调用 `pickCryptoAmount` 选偏移尾数；遇 `store.IsUniqueViolation` 冲突时将该金额加入本地排除集合并重新生成 `order.ID` 与 `OutTradeNo` 重试，非唯一约束错误立即返回。
- **F-5（中）管理员会话级 2FA 绑定** — `internal/store/store.go`、`internal/console/server.go`、`admin.go`、`accounts.go`、`web/dist/index.html`
  - `sessions` 新增 `totp_verified`：密码登录与注册创建的会话为 `false`，`/2fa/verify` 成功签发的会话为 `true`；`/2fa/enable` 成功会把当前会话标记为 `true` 并调用 `RevokeUserSessions` 吊销该账号所有其他会话。
  - `requireAdmin` 在 `AdminRequire2FA` 开启时同时要求 `u.TOTPEnabled` 和当前会话的 `totp_verified`（每请求从 DB 会话读取，非缓存）。`/api/me` 与 `/api/summary` 返回 `session_totp_verified`。
  - 前端 `adminTwoFABlocked()` 纳入 `session_totp_verified`：未启用 2FA 引导去 Account 绑定；已启用但当前会话未过 2FA 时提示退出并用身份验证器重新登录，避免旧密码会话或半绑定状态访问后台。
- **F-6（中）2FA 计数与消费原子化** — `internal/store/accounts.go`、`internal/console/accounts.go`
  - 删除分离的读取与自增方法，新增 `ClaimTwoFAAttempt`：`update twofa_challenges set attempts = attempts + 1 where token_hash = $1 and attempts < $2 returning ...` 单语句原子预占一次尝试。达到上限返回 `ErrNotFound`，handler 删除该 challenge 并返回 401 `invalid_challenge`。
  - 验证成功后使用 `ConsumeTwoFAChallenge`（`delete ... returning user_id`）原子消费 challenge，并发提交有效验证码也只有一个请求能走到 `startSession`。
- **F-7（中）2FA 禁用保护与 TOTP 防重放** — `internal/auth/totp.go`、`internal/store/accounts.go`、`internal/console/accounts.go`、`web/dist/index.html`
  - `/2fa/disable` 现在要求密码校验通过（错误返回 403）后还必须提供有效 TOTP 或一次性恢复码（缺失/错误/重放均返回 400）；前端禁用卡片新增验证码输入框。
  - `/2fa/enable` 与 `/2fa/disable` 使用 `twofaMgmtLimiter` 按 `enable:<uid>` / `disable:<uid>` 限流 20 次/10 分钟。
  - `users` 新增 `last_totp_step`，`auth.VerifyTOTPStep` 以常量时间比较返回命中的时间步，`ClaimTOTPStep` 以 `last_totp_step < step` 原子推进；enable、verify、disable 三个入口统一执行防重放（此项同时关闭了 F-12 的重放部分）。

### 7.2 回归测试与验证结果

- **新增测试**：
  - `internal/e2e/security_fixes_test.go`：
    - `TestGatewayFailoverBillingReconciliation`：覆盖免费→付费故障转移正确按付费价格扣款（精确核对余额、`total_spent_micro`、consume ledger）、付费→免费故障转移释放原 hold 且余额不变、付费候选余额不足不阻断免费候选降级（200 且无 hold 残留）、纯付费候选余额不足返回 402 且无 hold 残留。
    - `TestCryptoOrderConcurrentAmounts`：16 个 goroutine 并发创建加密订单全部成功且 `crypto_amount` 两两不同。
    - `TestTwoFAConcurrencyAndReplay`：40 路并发 `ClaimTwoFAAttempt` 恰好 5 次成功、20 路并发 `ConsumeTwoFAChallenge` 恰好 1 次成功、`ClaimTOTPStep` 拒绝同步重放与旧步、HTTP 10 路并发提交同一有效 TOTP 码只返回 1 次 200 且只创建 1 个 session。
  - `internal/payments/crypto_test.go`：`parseChainBlockNumber`（hex/十进制/非法值）与 `pickCryptoAmount`（偏移去重、零汇率拒绝）。
- **更新的既有测试**：`accounts_test.go`（启用 2FA 后当前会话已验证、下一时间步验证码、TOTP/恢复码重放拒绝、禁用需密码+验证码）、`p1p2_test.go`（ERC20 确认数不足保持 pending、纯密码旧 session 在强制 2FA 下仍 403、完整 2FA 登录后放行）、`payments_test.go`（mock TronGrid 支持块高与交易详情 RPC、确认数不足保持 pending）、`store_c1_test.go`（`AdjustWalletHold` 增减/超额回滚/归零退款与 `ChargeWallet` 幂等）。`config_test.go` 增加确认数默认值、覆盖与非法值断言。
- **执行验证**：`gofmt`、`go build ./...`、`go vet ./...` 全部通过；所有非 e2e 包单元测试全部通过；上述 9 个针对性 e2e 测试在真实嵌入式 PostgreSQL 上全部通过（171.662s）；**全量 e2e 套件回归全部通过**：`go test ./internal/e2e/ -count=1 -timeout 20m` → `ok github.com/316878750/freetoken/internal/e2e 525.420s`。
- **运维注意**：启用 2FA 的老管理员若只有密码会话，升级后首次访问 `/api/admin/*` 会收到 403，需要重新登录并完成一次 2FA（或去 Account 重新验证一次）。加密货币收款默认确认数提高到 TRC20 19 / ERC20 12，链上到账确认会比原先「一见转账即开通」稍慢但更抗重组；如需调整可修改对应环境变量。

## 8. 低危加固项（P2）实施与验证记录（2027-01-02）

### 8.1 逐项实施明细

- **F-8 CSV 公式注入中和** — `internal/console/p1p2.go`
  - `writeCSV` 对每个单元格调用 `csvSafeCell`：以 `=`、`+`、`@` 开头、以 `-` 开头但不是纯数字（`strconv.ParseFloat` 校验通过的真负金额保持原样，避免破坏数值列）、或含 Tab/CR/前导空格后接公式符的单元格一律前置 `'`。
- **F-9 日志 IP 信任边界统一** — `internal/httpapi/httpapi.go`、`internal/metrics/http.go`、`cmd/freetoken/main.go`
  - 移除数据面的 `middleware.RealIP`（它无条件用 `X-Forwarded-For` 覆写 `RemoteAddr`）。数据面访问日志与持久化 `request_logs` 改为和 Console 一致，调用 `httpx.ClientIP(r, trustProxy)`，仅在 `FREETOKEN_TRUST_PROXY=true` 时采信 XFF。新增 `SetTrustProxy` 与 `AccessMiddlewareWithTrust` 动态读取开关。
- **F-10 CSP 与 HSTS** — `internal/console/server.go`、`internal/httpapi/httpapi.go`、`web/dist/index.html`
  - Console `buildCSP` 在启动时解析内嵌 `index.html` 中的非 `src` `<script>` 块，计算每段正文的 SHA-256 并写入 `script-src 'self' 'sha256-...'`（不放行脚本 `'unsafe-inline'`），其余策略为 `default-src 'self'; style-src 'self' 'unsafe-inline'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'` 等。
  - TLS 请求或 `FREETOKEN_ENV=production` 下返回 `Strict-Transport-Security: max-age=31536000; includeSubDomains`；数据面 JSON API 返回 `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`。
  - 前端 4 处 `<a href="javascript:void(0)">` 改为 `href="#"` 并在 click handler 中 `e.preventDefault()`，消除对 `javascript:` URL 的依赖以兼容严格 CSP。
- **F-11 请求日志丢弃指标化** — `internal/requestlog/requestlog.go`、`internal/metrics/metrics.go`
  - 新增 Prometheus 指标 `freetoken_request_logs_dropped_total`（单调累计计数，队列满溢出时 +1、批量写库失败时按整批条数累加）与 `freetoken_request_logs_queue_depth`（队列深度 gauge），写库失败的 Warn 日志同时携带 `dropped_total`。
- **F-12 TOTP secret 信封加密与惰性迁移** — `internal/vault/vault.go`、`internal/store/accounts.go`、`store.go`、`internal/console/accounts.go`
  - `vault` 新增域分离子密钥 `freetoken/totp-secret/v1` 与 `EncryptTOTPSecret` / `DecryptTOTPSecret`：AES-256-GCM 密文以 `enc:v1:<base64(nonce|ct)>` 单字段落库（无需改表结构），AAD 绑定 `totp-user|<userID>`，防止攻击者通过数据库写权限互换两个用户的 TOTP secret。
  - `SetTOTPSecret` 写入前自动加密；新增 `Store.ResolveTOTPSecret(ctx, u)` 供 enable/disable/verify 三个 handler 调用：解密返回明文；若读到旧版明文（无 `enc:v1:` 前缀），自动用 `update ... where totp_secret = $old` CAS 比较交换写回密文完成无停机迁移。
  - `main.go` 与 e2e 环境均通过 `st.SetTOTPVault(v)` 启用加密（`main.go` 每次启动都会执行，旧库无需额外操作）。
- **F-13 限流多实例边界** — `cmd/freetoken/main.go`、`README.md`、`README.en.md`
  - 按报告给出的最低建议口径落地（未引入 Redis 外部依赖）：`Env=production` 启动时输出结构化 Warn 日志明确「限流器与冷却为单实例内存态，多副本需在网关统一限流或会话粘滞」，README 双语安全章节补充部署边界说明。
- **F-14 调试 SSE dump 安全** — `internal/httpapi/httpapi.go`
  - `FREETOKEN_ENV=production` 时强制忽略 `FREETOKEN_DEBUG_SSE=1`（启动设置时输出 Warn 日志），杜绝生产泄露用户对话内容到磁盘；开发开启时 dump 目录权限收紧为 `0700`、文件权限 `0600`。
- **F-15 上游错误密钥模式脱敏** — `internal/gateway/gateway.go`
  - 新增 `redactUpstreamSecrets` 多模式替换：`sk-*`、`Bearer *`、URL 查询参数 `key/api_key/apikey/token/access_token/client_secret`、JSON/kv 中的 `api_key/token/secret/password` 字段值、40 位以上连续 hex 凭据均替换为 `•••redacted`。
  - 应用于 `sanitizeUpstreamMessage`（429/400 等响应的上游详情与 attempts detail）以及网络错误 `callErr.Error()`（避免代理 URL 查询串泄密）。
  - **设计取舍说明**：既有测试与产品契约明确要求聚合 429 向调用方返回 `attempts`（`provider_id`、`••••` key 尾号、`error_code` 和脱敏 detail）以便诊断候选失败原因，因此保留该结构而不整体剥离 `attempts`；脱敏后已不会泄露上游密钥本体。
- **F-16 流式上游空闲超时** — `internal/httpapi/httpapi.go`
  - 流式响应体包装 `idleTimeoutBody`：每次 `Read` 启动 `upstreamTimeout`（默认 90s，可通过 `SetStreamIdleTimeout` 调整）定时器，超时未收到任何上游字节则主动关闭上游 `Body` 打断阻塞读取，返回 `errStreamIdleTimeout`，并将该请求记账为 `status='stream_error'`、`error_code='upstream_stream_timeout'`，同时正常释放钱包冻结。健康持续出 token 的长流不会被总时长硬截断（上游首字节响应头超时原本已由 `egress` 的 `ResponseHeaderTimeout` 覆盖）。
- **F-17 告警 cooldown 过期清理** — `internal/alerts/alerts.go`
  - `Service` 记录 `lastPrune`，在 `Fire` 持锁路径每 10 分钟清理一次 `cooldown` map 中距今超过 24 小时的条目（24h 大于全系统所有告警 cooldown 的最大值 1h，不会缩短任何活跃冷却窗口），避免高基数 label 组合长期无限膨胀。

### 8.2 新增测试与验证结果

- **新增单元测试**（全部通过）：
  - `internal/console/security_hardening_test.go`：CSV 公式中和（含负金额不误伤）、CSP 精确 hash 与 script-src 禁 unsafe-inline、生产/TLS HSTS 分支。
  - `internal/vault/totp_test.go`：TOTP 加密往返、随机 nonce 非确定性、跨 userID AAD 解密失败、旧明文 passthrough。
  - `internal/gateway/redact_test.go`：五类密钥格式脱敏与 `sanitizeUpstreamMessage` 集成。
  - `internal/alerts/alerts_test.go`：冷却抑制与 24h 过期清理。
  - `internal/httpapi/stream_timeout_test.go`：`idleTimeoutBody` 阻塞打断与活跃流不误杀、`production` 环境强制关闭 `debugSSE`。
  - `internal/requestlog/requestlog_test.go`：缓冲队列 4096 满后溢出丢弃计数并导出到指标文本。
- **新增 e2e 测试** `internal/e2e/security_low_test.go`：
  - `TestLowRiskHardeningE2E`：验证 `TrustProxy=false` 时伪造 XFF 不污染 `request_logs.ip`、`TrustProxy=true` 时正确采信 XFF；Console 与数据面 CSP 响应头；完整走 HTTP 开启 2FA 后原始 DB `totp_secret` 为 `enc:v1:` 密文且可正常解析、`ResolveTOTPSecret` 将手动注入的旧明文自动迁移为密文。
  - `TestUpstreamErrorRedactionAndStreamIdleTimeout`：上游 400 回显真实 `sk-*` key 时 HTTP 响应已脱敏；上游发一个 SSE chunk 后挂死时，500ms 空闲看门狗在 5 秒内关闭流、保留已收 chunk、写入 `stream_error / upstream_stream_timeout` 用量记录。
- **全量回归**：`gofmt`、`go build ./...`、`go vet ./...` 通过；全部非 e2e 包单元测试通过；**全量 e2e 套件回归全部通过**：`go test ./internal/e2e/ -count=1 -timeout 20m` → `ok github.com/316878750/freetoken/internal/e2e 716.422s`。Makefile 与 CI 的测试超时已在此前提至 `-timeout 15m`，足以覆盖当前套件时长。
