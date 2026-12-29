# 开源 Token 聚合平台选型与安全审计报告

> 审计日期：2026-12-29　|　数据来源：GitHub REST API（仓库元数据、Security Advisories）、仓库源码浅克隆静态阅读（freellmapi / new-api / gpt-load / AIClient2API）、项目 README / SECURITY.md
> 说明：本文是**静态代码与公开公告审计**，不是渗透测试；未审计 Electron 桌面端、前端依赖树与 CI 供应链。

---

## 1. 结论先行

1. **没有一个"开箱即用、可直接对外服务开发者"的免费模型聚合平台。** 现有开源项目分四类，解决的问题不同：
   - **免费额度聚合器**（FreeLLMAPI、OmniRoute）：自带几十到上百家免费 provider 适配、配额账本、失败切换；但都是**单操作者、个人自用**设计，没有多租户，ToS 明确禁止把 endpoint 分享给他人。
   - **多租户 key 分发网关**（New API、one-api）：运营商持有上游 key、给开发者发虚拟 token、计费配额——唯一成熟的"平台"底座，但安全债多，New API 是 AGPL。
   - **订阅 OAuth 池**（CLIProxyAPI、AIClient2API、gpt-load 订阅通道、sub2api）：把 Claude Code / Codex / Gemini CLI / Kiro 等订阅或免费额度转成 API，封号与法律风险最高。
   - **通用 AI 网关**（LiteLLM、Bifrost、Portkey、LLM Gateway）：做路由/可观测/多模型接入，不负责"免费额度"。
2. **安全记录最好的不是最火的。** FreeLLMAPI 目前 **0 条已发布安全公告**，密钥 AES-256-GCM 加密、密码 scrypt、客户端 token 只存哈希、自定义端点有 SSRF 防护、默认只监听 `127.0.0.1`；OmniRoute 有 **1 条 critical RCE**（CVE-2026-88062，3.8.52 才修完）；New API 有 **15 条公告（2 critical / 9 high）**；LiteLLM 有 **30 条仓库公告**，2026 年还发生过供应链投毒与 KEV 级漏洞。
3. **最大风险不是代码，而是商业模式与上游 ToS 的冲突。** "收集全世界的免费模型，提供给开发人员"如果指"平台持有免费 key、对外发 token 给大量开发者"，直接撞上多数 provider 的 no-resale / no-sharing / one-account 条款，结果是封号、上游断供。可行的三条路见第 6 节。
4. **建议**：不要整仓 fork 某一个。以 **FreeLLMAPI 的数据面思路（provider 适配 + 配额账本 + 路由）** 为参考，**自研薄控制面（多租户 / 计费 / 审计）**，配一个独立密钥库和硬化出站网关；New API 只作为控制面参考或"对外发 token"的备选底座。

---

## 2. 候选清单（2026-12-29 核验）

| 项目 | Stars | 许可证 | 最近推送 | 类型 | 已发布公告 | 一句话结论 |
|---|---:|---|---|---|---|---|
| [tashfeenahmed/freellmapi](https://github.com/tashfeenahmed/freellmapi) | 70.2k | MIT | 12-29 | 免费额度聚合（单用户） | 0 | **首选参考/底座**，安全工程最扎实 |
| [cheaper-inference/OmniRoute](https://github.com/cheaper-inference/OmniRoute) | 97.5k | MIT | 12-29 | 免费额度聚合（单用户） | 4（1 critical） | 目录最大，但复杂、有 RCE 前科、含反检测特性 |
| [QuantumNous/new-api](https://github.com/QuantumNous/new-api) | 54.4k | AGPL-3.0（§7 署名条款） | 12-28 | 多租户 key 分发 | 15（2 critical / 9 high / 4 medium） | **对外发 token 的唯一成熟底座**，需大修 |
| [songquanpeng/one-api](https://github.com/songquanpeng/one-api) | 37.6k | MIT | 停滞（2025-02 后无功能提交） | 多租户 key 分发 | CVE-2023-54427（9.8，无补丁） | **不要用** |
| [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) | 61.5k | MIT | 12-28 | 订阅 OAuth 池 | 2 high | ToS/封号风险高，OAuth 明文落盘 |
| [justlovemaki/AIClient2API](https://github.com/justlovemaki/AIClient2API) | 9.1k | GPL-3.0 | 12-26 | 订阅 OAuth 池 | 0（代码仍有 `admin123` 默认口令检查） | 不建议 |
| [tbphp/gpt-load](https://github.com/tbphp/gpt-load) | 7.3k | MIT | 12-29 | 多凭据网关 | 7（1 high / 6 medium，均已修） | 工程规范好；v2 仍是 rc；订阅通道有 ToS 风险 |
| [BerriAI/litellm](https://github.com/BerriAI/litellm) | 66.3k | MIT + 企业目录商业许可 | 12-29 | 通用 AI 网关 | 30（2 critical / 12 high），pip 累计 46 | 成熟但攻击面最大，别直接暴露公网 |
| [maximhq/bifrost](https://github.com/maximhq/bifrost) | 10.7k | Apache-2.0 | 12-29 | 通用 AI 网关 | 7（1 critical RCE / 3 high） | 性能好，历史上默认关闭认证 |
| [Portkey-AI/gateway](https://github.com/Portkey-AI/gateway) | 13.6k | MIT | 11-20 | 通用 AI 网关 | 1 medium | 2026 年中后维护明显放缓 |
| [theopenco/llmgateway](https://github.com/theopenco/llmgateway) | 1.8k | AGPL-3.0 | 12-29 | 通用 AI 网关 | 18（2 critical / 11 high） | 体量小、公告多，暂不推荐 |
| [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api) | 48.3k | LGPL-3.0 | 12-29 | 订阅额度池 | 未深审 | 同类项目，本次未做代码审计 |
| [open-free-llm-api/awesome-freellm-apis](https://github.com/open-free-llm-api/awesome-freellm-apis) | 7.1k | MIT | 12-29 | 目录（非网关） | — | 做免费模型数据源/监控很好用 |

---

## 3. 代码级审计

### 3.1 FreeLLMAPI（重点，建议作为参考底座）

**定位**：87 家免费 provider、1,313 个免费模型端点、宣称 10.1B tokens/月，统一 `/v1`；Express + SQLite + React dashboard + Electron 桌面端；MIT。

**做得好的地方（源码核验）**

- **首次启动安全**：`/setup` 创建管理员；当端口对 LAN/反代开放时，必须输入启动日志里的一次性 setup code（`server/src/routes/auth.ts`、`lib/setup-code.ts`），避免"暴露在公网的新实例被抢注"。
- **密码**：scrypt（16B 随机盐、64B 哈希、`timingSafeEqual` 比较），无外部依赖（`lib/password.ts`）。
- **客户端 token**：只存 `token_hash`（`server/src/db` 迁移中 sessions/url_tokens/client_profiles 均为 hash 列），明文只在创建时展示。
- **上游密钥**：AES-256-GCM，随机 IV 与 auth tag 分列存储；生产环境强制要求 32 字节 hex 的 `ENCRYPTION_KEY`；非生产 fallback 才在 DB 旁生成 `.encryption-key` 并 chmod 0600；提供 `rotate-encryption-key` 脚本（`lib/crypto.ts`）。
- **SSRF 防护**：`custom` 是唯一用户可控 base_url 的平台，每次请求都重新做 `assertProviderUrlAllowed`（DNS 解析后判定，挡 metadata/link-local/私网），并强制 `redirect: 'manual'`，防止公网 URL 302 跳到内网（`lib/proxy.ts` 第 891 行起，注释指向 issue #440）。
- **默认暴露面**：`docker-compose.yml` 默认 `${HOST_BIND:-127.0.0.1}:3001`，注释写明 "single-user and must not be exposed"；README 建议对 LAN 开放时使用 setup code。
- **日志脱敏**：`log-redaction.ts` / `error-redaction.ts`，有对应单测。
- **公告**：GitHub 仓库当前 0 条已发布安全公告，且有 SECURITY.md 与私密报告渠道。

**风险与不足**

- **单用户模型**：迁移文件注释明确 "this is a single-user dashboard"，只有一个 dashboard 账号；没有租户隔离、没有按开发者的配额/计费/审计。要对外服务，**必须自研控制面**。
- **远端目录通道**：每 12 小时从 `freellmapi.co` 拉签名目录（Ed25519 固定公钥校验），把新模型、配额变化、"provider quirk fixes" 写入本地 DB。是数据更新而非代码执行，且签名固定，但仍是外部依赖；免费版比实时源晚 30 天，实时源是 $19/年 或 $49 买断的商业周边。
- **ToS 红线（项目自己写的）**：`docs/en/architecture/00-high-level-index.md` 的 ToS 审查结论是 "self-hosted, single-user, personal-use"；规则是 **one account per provider / no reselling / no sharing your endpoint with other humans / don't hammer a free tier as a paid production backend**。其中 Google Gemini 标 ⚠️、NVIDIA NIM 标 ⚠️（评估用途）、Cohere 标 ❌。
- **维护面**：87 家适配器 = 87 份上游契约，任何一家改协议或风控都要跟；10.1B/月是目录标称额度累加，不是可用容量。
- **桌面端**：Electron 桌面端用隐藏本地账号免密登录（README 自述），本次未深审其 IPC/更新机制，若采用建议裁掉。

### 3.2 OmniRoute（功能最全，但不建议做底座）

- 97.5k★、MIT、TypeScript；541 providers / 78 有免费额度 / 311 免费模型；AES-256-GCM 加密 key、OAuth PKCE + JWT；Electron/Android/PWA。
- **公告 4 条（2026-12-24 集中披露）**：
  - `GHSA-hf57-cqmx-p4gr` / **CVE-2026-88062 critical**：`POST /api/acp/agents` 注册自定义 ACP agent，`binary` / `versionCommand` 用户可控 → 版本探测时 RCE；3.8.49 只挡外网、3.8.50 限 version flag、3.8.52 才在 Windows 修完。
  - `GHSA-6wg5-cqxw-4w59` medium：`OMNIROUTE_BASE_PATH` 子路径部署时管理路由 scope 降级，低权限 `oma_` token 可调 admin 路由（key groups、resilience 设置等）。
  - `GHSA-pmv7-mwg4-92mv` medium：`/api/oauth/cliproxy-import` 读取宿主机 CLIProxyAPI 凭据文件但未做 loopback 限制；登录关闭时任何可达者都能导入并冒用账号。
  - `GHSA-g5mw-8gc8-p597` low：PII 脱敏漏了 5 类（美国手机号、IPv4/IPv6、AWS key ID、通用 API key）。
- **特性风险**：内置流量检查 / MITM 与 TLS 指纹伪装（stealth）以绕过上游 bot 检测；目录把部分 provider 的 ToS 标为 caution/avoid 仍默认参与路由。这些是明确的反检测设计，合规风险高，做自有项目应裁剪。
- **数据口径**：宣传 "~11.8B free tokens/month"，但自家图注写明 "~135M a month counting each shared quota once"——11.8B 是目录行累加且包含已结束活动，不能当真实容量。
- 仓库约 4.7GB、437 个 open issues、发布节奏极快（release/v3.8.57），审计与跟进成本高。

### 3.3 New API（对外发 token 的成熟底座，但必须大修）

- Go + Gin；OpenAI / Claude / Gemini 兼容；渠道权重/优先级、token 配额、多租户、支付、插件；SQLite/MySQL/PostgreSQL。
- **公告 15 条（2 critical / 9 high / 4 medium）**，典型：
  - `GHSA-8r8v-xf7q-rcpr` critical：配额计费整数溢出 → 负数扣费（自我充值）。
  - `GHSA-6x2c-phff-wx57` critical：用户列表 API 泄露 root access token → 提权。
  - `GHSA-v5c3-6wvc-pc2q` high：SSRF 过滤可被 `0.0.0.0` 绕过。
  - `GHSA-xff3-5c9p-2mr4` high：Stripe webhook 空 secret 签名绕过 → 无限额度。
  - `GHSA-j6gc-4893-qwmp` high：Redis 用户配额缓存覆盖 → 配额绕过。
- **默认配置**：`docker-compose.yml` 中 PG / Redis 密码均为 `123456`（有 ⚠️ 注释提醒修改），3000 端口对外发布。
- **密钥存储**：未发现渠道 key 的应用层加密（`CryptoSecret` 用于 HMAC/会话，不是渠道 key 加密）→ 上游 key 明文在 DB，DB 或备份泄露即全部失守。
- **许可证**：AGPL-3.0，附加 §7 条款：修改版必须保留 "Frontend design and development by New API contributors." 及项目链接；闭源商用需联系商业授权。
- **结论**：能对外发 token，但必须：升级最新 rc、改默认口令与端口暴露、渠道 key 加信封加密、逐条回归 15 条公告、加限流/WAF/审计，并接受 AGPL 义务。

### 3.4 其他项目速览

| 项目 | 关键发现 |
|---|---|
| one-api | main 自 2025-02 后无功能提交；CVE-2023-54427 / GHSA-5jg6-qvj2-49xv（默认 root/`123456`，CVSS 9.8，无补丁）→ 淘汰 |
| CLIProxyAPI | 2 条 high：zstd 解压无上限导致内存耗尽、慢请求耗尽 fd；OAuth 凭据以明文 JSON 存 `auth-dir`；示例默认 key 风险；核心是把订阅 CLI 额度转 API → 封号风险 |
| AIClient2API | 代码仍有 `admin123` 默认口令校验（`src/ui-modules/config-api.js:123`）；OAuth 账号池；GPL-3.0；近期修过"日志泄露 API key" |
| gpt-load | 工程规范好：AES-256-GCM + 域分离密钥、默认监听 `127.0.0.1`、SECURITY.md、7 条公告（1 high / 6 medium，均已修）；但 v2.0.0 仍是 rc；订阅通道（Codex/Claude/Antigravity/Grok）同样有 ToS 风险 |
| LiteLLM | 30 条仓库公告 + pip 累计 46 条；CVE-2026-42208 SQLi（CISA KEV）、CVE-2026-42271 MCP 命令执行（KEV）；公开报道 2026-10 的 1.107.0 PyPI/Docker 供应链投毒 → 仅适合内部可信网络 |
| Bifrost | 1 critical（MCP stdio RCE，`GHSA-86gf-xh3g-rvxq`）+ 3 high；历史上 dashboard 认证默认关闭，公网暴露即高危 |
| Portkey Gateway | 仅 1 条 medium；2026-05 后代码活动明显放缓，托管版与开源版功能差距大 |
| LLM Gateway (theopenco) | 18 条公告（2 critical / 11 high），体量小，暂不推荐 |

---

## 4. 横向风险清单（做自有平台必须解决的 8 件事）

1. **默认口令 / 默认无认证**：这是所有事故的第一名（one-api、New API compose、AIClient2API、Bifrost、CLIProxyAPI）。→ 首次启动生成随机管理员口令或一次性 bootstrap token；拒绝弱口令；管理面独立端口、仅内网/VPN。
2. **上游密钥落盘**：→ 信封加密（每租户 DEK + KMS/环境主密钥，密文与密钥分离）、支持轮换、解密仅限单请求内存作用域、禁止日志打印（gpt-load 曾把 AUTH_KEY 写进日志）。
3. **SSRF**：→ 出站域名 allowlist、DNS 解析后校验 IP、禁 3xx 跟随、禁 metadata/私网/回环/link-local/IPv6 映射（New API 与 Bifrost 都栽在 base URL / 过滤绕过上）。
4. **多租户隔离**：→ token 哈希存储、按租户配额/并发/速率限制、越权回归（gpt-load 的 Responses 资源跨 key 访问公告）。
5. **计费正确性**：→ 整数溢出、负数、并发扣费、缓存一致性（New API 两条 critical 都在这里）。
6. **供应链**：→ 锁版本 + lockfile、SBOM、镜像签名与扫描、禁止自动执行远端代码/目录（LiteLLM 投毒事件是教训；FreeLLMAPI 的远端目录也要固定公钥并只当数据用）。
7. **日志与隐私**：→ 默认不存 prompt/completion，或脱敏 + 保留期 + 用户可关闭；PII 脱敏覆盖全类型。
8. **滥用与成本**：→ 免费额度会被刷、被转卖；按 IP/token/模型多维限流、异常检测、封禁与申诉通道。

---

## 5. 合规与 ToS（比代码更关键）

- 多数免费层条款：**一人一号、禁止转售/再分发、禁止共享 endpoint、禁止把免费额度当生产后端**。FreeLLMAPI 自己的总结就是：one account per provider / no reselling / no sharing your endpoint with other humans。
- **订阅 OAuth 类**（CLIProxyAPI、AIClient2API、gpt-load 订阅通道、sub2api）：把个人订阅或 CLI 免费额度转成 API，明确违反官方客户端使用边界，封号 + 法律风险。
- **中国境内向公众提供生成式 AI 服务**：需履行备案/安全评估等义务（New API 文档也提示不要面向公众提供未备案的 GenAI 服务）；做公共平台前先确认合规路径与主体。
- **结论**：纯"收集免费 key 转卖/共享"的模式不可持续；可行模式见下节。

---

## 6. 怎么优化成自己的项目

### 三条路线

| 路线 | 定位 | 上游来源 | 合规风险 | 变现 | 适用 |
|---|---|---|---|---|---|
| **A. BYOK 聚合平台（推荐）** | 免费模型导航 + 统一接入层 + 密钥保险箱 | 每个开发者绑定自己的 provider 账号/key | 低（不转售、不共享账号，仍需逐家核对） | 高级目录/实时配额、团队共享池、托管版、私有部署 | 想做开发者社区/工具 |
| **B. 合规免费模型池** | 平台发 token 的真·免费模型 | 自托管开源模型（vLLM/SGLang 跑 Qwen/DeepSeek/GLM 等）+ 明确允许转售/合作的 provider | 低-中（取决于 provider 协议） | 广告/赞助/增值、企业私有化 | 有 GPU 预算、想长期做平台 |
| **C. 内部/团队自用** | 单操作者 + 小团队 | 自己的免费账号 | 中（个人自用边界内） | 不商业化 | 先验证需求 |

### 推荐架构（A/B 共用）

```
开发者 / SDK
    │  Bearer token（哈希存储、可吊销、带配额）
    ▼
┌───────────────────────────── 数据面（公网）─────────────────────────────┐
│ 鉴权 → 限流/并发 → 协议转换(OpenAI/Claude/Gemini) → 路由/降级 → 流式转发 │
│         │                    │                    │                     │
│     配额账本            密钥库(信封加密)        模型目录/健康检查        │
└─────────┼────────────────────┼────────────────────┼─────────────────────┘
          │                    │                    │
          ▼                    ▼                    ▼
      出站代理：域名 allowlist + DNS 解析后 IP 校验 + 禁 redirect + 超时/响应体上限
          │
          ▼
     上游 provider（按 ToS 状态打标：allowed / caution / forbidden）
──────────────────────────────────────────────────────────────────────────
控制面（独立端口 / 内网 / VPN）：用户/组织/RBAC、token 管理、计费、审计、运营后台
```

- 数据面与控制面分进程、分端口；控制面绝不暴露公网。
- 密钥库：每租户 DEK + 主密钥在 KMS/环境变量；DB 只存密文；轮换与审计留痕。
- 出站：只允许目录内域名；禁 `169.254.169.254`、私网、回环、IPv6 映射；禁跟随重定向。
- 供应链：不整仓 fork 大而全项目；吸收 MIT 项目的适配器与路由思路并保留版权声明，核心自研。

### 底座选择建议

- **最快验证**：fork FreeLLMAPI（MIT，单用户）→ 增加多租户/计费/对外鉴权；把远端目录改为自建签名源或关闭；裁掉 desktop/Electron。
- **直接对外发 token**：New API 最新 rc + 第 4 节加固清单（或购买商业授权规避 AGPL）。
- **不推荐**：OmniRoute 整仓（4.7GB、RCE 前科、MITM/stealth 特性）、one-api（停更）、LiteLLM 直接公网暴露。

---

## 7. 待讨论（需要你拍板）

1. **目标形态**：BYOK（用户自带 key）还是平台发 token（平台持有上游 key）？
2. **用户范围**：公开注册 / 邀请制 / 企业内部？
3. **商业目标**：免费引流 + 增值，还是直接订阅收费？
4. **部署与合规**：面向中国大陆用户还是海外？是否需要备案/主体？
5. **技术栈偏好**：Go / TypeScript / Python？团队规模与维护投入？
6. **许可证**：是否接受 AGPL（New API）或 GPL（AIClient2API）义务？

---

## 8. 审计方法与局限

- 数据核验时间 2026-12-29；元数据与公告来自 GitHub REST API；对 freellmapi / new-api / gpt-load / AIClient2API 做 `git clone --depth 1` 后的静态阅读。
- OmniRoute 仓库约 4.7GB，仅做元数据、公告与 README 审计，未读全量源码。
- 未做动态渗透、未跑依赖扫描（建议正式选型前补：`npm audit` / `govulncheck` / Trivy / Semgrep），未审计 Electron 桌面端与 CI/CD 供应链。
- 克隆的参考源码位于 `D:/FreeToken/audit/`，仅供本次审计对照。
