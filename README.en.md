# freetoken

[English](README.en.md) | [简体中文](README.md)

A free-and-paid model aggregation gateway: platform administrators connect upstream channels (brand vendors or third-party relays) in the admin console and register a pool of upstream API keys; users sign up, create a platform API key (`ft_...`) and call every model through one OpenAI-compatible endpoint (`/v1/chat/completions`). The platform handles encrypted custody of upstream keys, the model catalog, automatic fallback, quotas, billing and usage accounting.

- **Single supply model (platform-hosted)**: users **never hold upstream vendor keys**; they can only create platform API keys and use the models served from the upstream API key pool — zero-priced free models are not charged, paid models are pre-authorised and settled against the wallet. Channel management is, by nature, onboarding upstream LLM resources (channel + upstream API keys + models).
- **Data plane**: `:8080`, public, `/v1/*`, authenticated with a platform API key (`ft_...`)
- **Control plane**: `127.0.0.1:8081`, registration/login, API keys, model square, wallet, usage + embedded web console (administrators additionally get channel/model/pricing/user management)
- **Regions**: supports `global` (default) and `cn` (`FREETOKEN_REGION`); both are now open and only tag the user/site region attribute (no feature gating by region). The console is English-only and all amounts are denominated in USD
- **License**: [AGPL-3.0](LICENSE)

> Version `0.1.0` is runnable: strict config validation, migrations, signup/login, envelope-encrypted custody of upstream API keys, Top 10 vendor catalog seed, `/v1/chat/completions` streaming/non-streaming, failure cooldown and cross-vendor fallback, usage ledger, upstream API key pool and wallet billing (including cache prices), model square, admin console, local docker-compose and a real-upstream smoke script.

## Architecture

```
 Developer ── Bearer ft_... ──▶ :8080  /v1/models  /v1/chat/completions  /v1/embeddings
                                      │
                                      ├─ Auth (token hash) → quota reservation (RPM/RPD/TPM)
                                      ├─ Routing: auto / public model ID (public_id) / provider/model_id / model_id
                                      ├─ Candidates: upstream API key pool (channels with a usable upstream key + enabled models: zero-priced free / paid wallet billing)
                                      ├─ Decrypt upstream API key (KEK → platform subkey → AES-256-GCM)
                                      ├─ Egress guard (domain allowlist, DNS validation, no redirects)
                                      └─ Adapter (openai / anthropic / gemini) → cool down and try the next candidate on 429/5xx before the first byte
                                      
 Browser ── cookie ──▶ 127.0.0.1:8081  /api/* + embedded console
                         Sign up / in · API keys · Model square · Wallet/Billing · Usage
                         Admin: channel wizard / upstream API key pool / models / groups / special discounts / users / audit
                                      
                    PostgreSQL 17: users / sessions / providers / models /
                    upstream_api_keys / api_tokens / upstream_api_key_quota_windows /
                    user_platform_windows / usage_events (monthly partitions) /
                    wallet_holds / payment_events / audit_logs
```

## Quick start

### Option 1: Docker Compose (recommended)

```bash
cp .env.example .env
# generate a master key and put it into FREETOKEN_MASTER_KEY in .env
go run ./cmd/freetoken genkey

docker compose up --build
```

After startup:

- Console: <http://127.0.0.1:8081> (loopback only)
- Data plane: `http://localhost:8080/v1`

### Option 2: local Go process

Requires Go 1.27.5+ (with the standard-library fix for GO-2026-7052) and a PostgreSQL 17 instance.

```bash
export FREETOKEN_ENV=development
export FREETOKEN_DATABASE_URL='postgres://freetoken:freetoken_local_dev@127.0.0.1:5432/freetoken?sslmode=disable'
export FREETOKEN_MASTER_KEY="$(go run ./cmd/freetoken genkey)"
export FREETOKEN_COOKIE_SECURE=false

go run ./cmd/freetoken serve     # runs migrations, creates partitions and seeds the catalog on startup
```

### Option 3: local development without Docker (Windows-friendly)

When Docker is unavailable, the built-in `devdb` command starts a local PostgreSQL 18 (the first run extracts ~80 MB of binaries and takes ~30 seconds):

```bash
# Terminal A: start the database (data lives in the user cache dir freetoken/devdb, Ctrl+C to stop)
go run ./cmd/devdb

# Terminal B: start the gateway
export FREETOKEN_ENV=development
export FREETOKEN_COOKIE_SECURE=false
export FREETOKEN_DATABASE_URL='postgres://freetoken:freetoken_local_dev@127.0.0.1:5432/freetoken?sslmode=disable'
export FREETOKEN_MASTER_KEY="$(go run ./cmd/freetoken genkey)"   # put it in .env and source it to reuse the same key
# If direct calls to Groq / Cerebras are blocked by Cloudflare (Test returns http_403), route upstream calls through a local proxy:
# export FREETOKEN_UPSTREAM_PROXY=http://127.0.0.1:7890
go run ./cmd/freetoken serve
```

`devdb` listens on `127.0.0.1` only and is for development only; use `-port` to change the port, `-data` to change the data directory and `-verbose` to see database logs.

Common subcommands:

```bash
freetoken serve                          # start the server
freetoken migrate                        # run migrations and partition maintenance only
freetoken seed                           # upsert the built-in vendor/model catalog only (never overwrites admin-edited rows)
freetoken admin create -email a@b.com -password '...'   # create/promote an administrator
freetoken genkey                         # generate a base64 32-byte master key
freetoken version
```

## Usage flow

1. Open the console at <http://127.0.0.1:8081> and sign up (default `free` plan; platform call quotas per tier live in `internal/plans`, the number of API keys is unlimited).
2. Go to **API Keys** and create an API key (`ft_` prefix, plaintext shown once, only SHA-256 stored), then open **Model square** to see the models currently offered and their discounted prices.
3. Call `/v1` with that token (available models come from the platform pool; free models cost nothing, paid models are pre-authorised and settled against the wallet balance):

```bash
# Streaming, auto routing + fallback on failure
curl -N http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"Hello"}]}'

# Call by public model ID (admin-defined public_id alias; same alias across channels falls back by priority)
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"Hello"}]}'

# Target a specific vendor/model (provider/model_id, always available)
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ft_..." \
  -H "Content-Type: application/json" \
  -d '{"model":"groq/llama-3.3-70b-versatile","messages":[{"role":"user","content":"Hello"}]}'

# List models available to the current account
curl http://localhost:8080/v1/models -H "Authorization: Bearer ft_..."
```

Responses carry `X-Request-Id`, `X-Provider`, `X-Model` and `X-Fallback-Count` headers so you can see which vendor was hit and how many fallbacks occurred.

## Terminology (Model ID vs upstream API key)

- **Model ID**: the upstream model name (e.g. `llama-3.3-70b-versatile`, `kimi-k3.1-pro`), stored in `models.model_id` and exposed as `model_id` in admin API JSON (renamed from `model_key` in migration `0010`); the console shows it as **Model ID**. It is **not a secret** — just the `model` value sent to the upstream request body.
- **Upstream API key**: the real key issued by an upstream vendor (`gsk_...`, `sk-...`), entered under "Channels → Upstream API keys" and stored encrypted (table `upstream_api_keys`, renamed from `platform_keys` in migration `0010`). The UI only shows the last characters; it is sent upstream as `Authorization: Bearer <upstream API key>`.
- **Internal auto-increment primary key**: the numeric reference to `models.id` is called `catalog_model_id` in the database and APIs (renamed from `model_id` in migration `0010` to avoid clashing with the string Model ID).
- Relationship: one channel (provider) can hold several upstream API keys used in rotation; each model under that channel has its own Model ID; upstream quota is counted per "upstream API key × Model ID".

## Public model ID (public_id / model alias)

`models.public_id` (migration `0009`) is the **caller-facing model ID**, set by administrators in "Models" (optional, up to 128 characters, no whitespace/control characters, `auto` is reserved):

- **Exposure**: models with a `public_id` appear in `GET /v1/models` under the alias (`owned_by: "freetoken"`), listed once even when several channels share the alias; models without one still appear as `provider/model_id`.
- **Resolution order** (the `model` field of `/v1/chat/completions`): `auto` (all enabled models, in catalog order) → exact `provider/model_id` (a specific channel can still be targeted even if the model has an alias) → exact `public_id` (all enabled models sharing the alias) → bare Model ID (same upstream model across channels).
- **Fallback across channels sharing an alias**: models under the same `public_id` are tried by `priority` ascending (lower first) → `provider_id` → Model ID; on 429/5xx/404/invalid key the gateway moves to the next candidate and `X-Fallback-Count` records the switches; each candidate is billed with its own price/discount/upstream key.
- **Upstream Model ID unchanged**: the Model ID sent upstream (the `model` field of the upstream request body) is never rewritten by an alias; the alias only affects the public name and routing group.
- **Model square**: `GET /api/square` **publishes only models with a `public_id`** and returns only caller-facing fields: `id`, `call_id` (= `public_id`, the ID passed as `model`), `display_name`, `public_id`, `group_id`/`group_name`, `effective` (list/discounted price, discount multiplier, discount source, free flag), `balance_state`. Channel, upstream Model ID, `provider/model_id`, capabilities, context and other upstream routing data are never returned; the console's model square shows just three columns: **model name, price (per million tokens), discount**. Models without a `public_id` remain callable via `provider/model_id` but do not appear in the model square.
- **Validation**: `POST /api/admin/models` and `PATCH /api/admin/models/{id}` accept `public_id` (an empty string on PATCH clears the alias); invalid values return `400 invalid_public_id`; create/update writes an audit record (`public_id` field).

## Real-upstream smoke test (Groq / Cerebras / OpenRouter)

`cmd/smoke` walks a running instance through the real path: register a throwaway account → create an API key → read the models exposed by the upstream API key pool via `/v1/models` → send one streaming request per vendor → send one `auto` request to verify routing and fallback, printing first-token latency, total time, hit vendor and reply content. Upstream keys must already be registered by an administrator in the upstream API key pool; the smoke account itself holds no upstream credentials.

```bash
# Start the server and let an admin onboard channels and upstream API keys first (docker compose up -d or go run ./cmd/freetoken serve)
./scripts/smoke.sh
```

- If the pool has no usable model, the script tells you to ask an administrator to add upstream API keys.
- Flags: `-console`, `-api`, `-email`, `-password` (by default it registers a throwaway `smoke<timestamp>@example.com` account on each run).

## Billing, wallet and model square (stage C)

The platform bills models in the **upstream API key pool**: free models whose four prices are all zero never touch the wallet; models with any non-zero price are pre-authorised and settled against the wallet by actual usage. Every model on the platform is onboarded by an administrator; there is no bring-your-own-key path.

- **Platform eligibility**: a model is routable/sellable when the model is enabled + its channel is enabled + the channel has at least one usable upstream API key (not revoked, enabled, status not `invalid`/`disabled`) + the user's plan allows platform calls (`PlatformAllowed()`). `is_free` is only a "free tier/display" hint for the model square; whether a call is charged depends solely on whether the four prices are all zero (`Pricing.Free()`). Disabling a model or channel, or revoking the last upstream API key, removes the model from `/v1/models` and `/api/square` and calls return 404 / 400 `no_candidates`.

- **Pricing and discounts**: each model has four list-price fields: `price_input_micro` / `price_output_micro` / `price_cache_read_micro` / `price_cache_write_micro` (unit: micro-USD per million tokens, 1 USD = 1,000,000 micro-USD; all zero means no charge). A cache price of `0` means "no separate cache price": cached tokens fall back to the input price. Discounts use a single multiplier `discount_bps` (1..10000, 10000 = 1.0000 list, 8000 = 0.80). Resolution priority (first match wins, never multiplied): **special discount (user × model, unexpired) > group discount (when the group is enabled) > model discount > 10000 list**. Actual cost `cost = ceil((uncached×pin + cacheRead×pcacheRead + cacheWrite×pcacheWrite + out×pout) × bps / 10^10)` micro-USD, where `uncached = in − cacheRead − cacheWrite` (cached tokens are a subset of input tokens; the discount applies to the whole subtotal).
- **Cache token metering**: adapters normalise each protocol's prompt-cache fields into `upstream.Usage.CacheReadTokens` / `CacheWriteTokens`: the OpenAI-compatible protocol reads `usage.prompt_tokens_details.cached_tokens` (both streaming and one-shot responses; also accepts `prompt_cache_hit_tokens`), Gemini reads `usageMetadata.cachedContentTokenCount` and restores `prompt_tokens_details.cached_tokens` in the forwarded OpenAI-shaped `usage`; the Anthropic adapter normalises `cache_read_input_tokens` / `cache_creation_input_tokens` into the same pair and reconstructs total prompt tokens as `input_tokens + cache read/write`. `usage_events` records `cache_read_tokens` / `cache_write_tokens` and the price snapshot `cache_read_price_micro` / `cache_write_price_micro`.
- **Pre-authorisation and settlement**: paid platform requests are pre-authorised before forwarding with a `hold` based on "estimated prompt + max_tokens (default 1024)" (`HoldWallet` conditional debit; insufficient balance returns **402 `insufficient_balance`**); after the request finishes the actual token usage is settled (`SettleWallet`, refund or charge the difference, balance may go negative with a `consume` ledger entry and `total_spent_micro` accumulation); if the upstream fails or the client disconnects without usage, the hold is released in full (`ReleaseHold`); holds left over for more than 15 minutes by a crash are reclaimed at startup.
- **Signup bonus**: `FREETOKEN_SIGNUP_BONUS_MICRO` (default 0, allowed 0–1,000,000,000,000 micro-USD, i.e. up to $1,000,000); when enabled, new users get a wallet and a `signup_bonus` ledger entry.
- **User-facing APIs**: `GET /api/square` (model square: synced automatically with the model list, lists all enabled platform models — those with a `public_id` use the alias as `call_id`, others appear as `provider/model_id` consistent with `/v1/models`; fields are `call_id`/`display_name`/`public_id` + group, list/discounted prices including cache prices, discount multiplier and source, balance state `ok`/`insufficient`/`free`; no channel/upstream key routing data; also includes platform quota); `GET /api/wallet` (wallet summary + latest 100 ledger entries); `GET /api/summary` adds a `wallet` block; `/api/usage` events include `cost_micro`, discount and price snapshots, `cache_read_tokens` / `cache_write_tokens`.
- **Console pages**:
  - **OVERVIEW** adds a wallet card (balance / spent today / total spent / total recharged); the Quick start card has a **Create API key** button that jumps to API Keys.
  - **API Keys**: where users create/manage keys for `/v1` — enter a name to create (`ft_` prefix, plaintext shown once and copyable, only SHA-256 stored server-side), **unlimited count** (not capped by plan), list shows name/prefix/created/last used, Revoke (immediate 401); a `curl` example sits below (Base URL points to `:8080/v1`).
  - **Model square**: three columns only — **Model** (callable model name: alias or `provider/model_id`, with display name/group underneath), **Price / 1M** (discounted input/output price, discounted cache read/write price (shows `cache = input` when not set separately), list price), **Discount** (multiplier such as `0.80 ×` with a `special`/`group`/`model` source badge; no discount shows `1.0000 (list)`); no channel, upstream model key, capability, context, origin or balance columns. Filter by group tag and model name.
  - **Billing**: four cards (balance, spent today, total spent, total recharged) + wallet ledger table (type, amount, balance after, note/model/request).
  - **Usage** table adds **Cache hit** and **Cost** columns (`$x.xxxxxx` format, exact micro-USD).
- **Admin pages (added in stage C)**:
  - **Models**: form and table add **Public ID (public model name, optional alias; without it the model appears as `provider/model_id` in the model square)**, model group, list input/output prices and cache read/write prices (entered in "USD per million tokens", converted to micro-USD in the frontend), model discount (as a multiplier such as `0.80`), and filter by group; the table also shows a cache price row (`cache = input` when unset).
  - **Groups**: group CRUD (name, description, group discount multiplier, sort order, enable/disable); deleting a group leaves its models ungrouped, falling back to the model-level discount.
  - **Discounts**: set an override discount per "user × model" (multiplier, note, optional expiry; saving the same pair again overwrites it); the list shows user email, model, expiry status and allows removal.
  - **Users**: filter by email/nickname, status and plan; view a single user (wallet, latest 50 ledger entries, last 30 days of usage and events); change plan/status/role; wallet recharge (`recharge`) or adjust (`adjust`, may be negative but balance may not drop below 0). Built-in guards: you cannot ban/demote yourself (`self_guard`) and at least one active administrator must remain (`last_admin`).
- All admin APIs live under `/api/admin/*` and write audit records (`admin.group.*`, `admin.discount.*`, `admin.user.*`); amount limits are ±$1,000,000, price limits $100,000 per million tokens (same for all four price fields), `discount_bps` 1..10000.

## Account security (passwords, email verification and 2FA)

The console sidebar has an **Account** page offering the following self-service features (migration `0014_accounts`):

- **Change password**: `POST /api/auth/password/change` (session + CSRF required), verifies the current password and new password strength (new must differ from old); on success the current session is kept, every other session of the account is revoked, and `auth.password_change` is audited.
- **Forgot / reset password**: `POST /api/auth/password/forgot` emails a one-time reset link (`?reset_token=...`, valid 30 minutes, previous tokens of the same user are invalidated immediately); the same 200 response is returned whether or not the email exists to prevent account enumeration; `POST /api/auth/password/reset` validates the token, updates the password and revokes all sessions of the user. SMTP must be configured to actually send mail; without it, forgot still returns 200 but only logs and creates no token; `GET /api/auth/features` exposes `smtp_enabled` for the frontend.
- **Email verification**: `POST /api/auth/email/verify/send` sends a verification link (`?verify_email=...`, valid 24 hours, at most 5 emails per user per hour); `POST /api/auth/email/verify` consumes the token and sets `users.email_verified_at`. The frontend detects `verify_email` / `reset_token` in the URL during `boot()` and completes verification or opens the reset form automatically.
- **TOTP 2FA (optional)**: `POST /api/auth/2fa/setup` (verifies the current password, generates a pending secret and an `otpauth://` link) → `POST /api/auth/2fa/enable` (verifies a 6-digit TOTP, enables 2FA and returns 10 recovery codes once; only SHA-256 hashes are stored; marks the current session `totp_verified = true` and revokes all other sessions of the account) → `POST /api/auth/2fa/disable` (requires **both the current password and an unused TOTP or recovery code**; the disable form in the UI collects the code). Once enabled, `POST /api/auth/login` with a correct password does not create a session but returns `{twofa_required:true, challenge, expires_in:300}`; the client then calls `POST /api/auth/2fa/verify` (challenge + 6-digit TOTP or recovery code) to finish signing in and mint a session with `totp_verified = true` (migration `0016_security_hardening`). Challenges are valid for 5 minutes with at most 5 attempts (`ClaimTwoFAAttempt` claims attempts atomically so concurrent guesses never exceed the cap; `ConsumeTwoFAChallenge` consumes the challenge atomically so concurrent correct submissions only mint one session); recovery codes are single-use. `/2fa/enable` and `/2fa/disable` are rate-limited per user+action at 20 attempts per 10 minutes, and used TOTP time steps are rejected for replay via `users.last_totp_step` (on enable, verify and disable).
- **Mail delivery**: `internal/mailer` speaks SMTP directly (`starttls` / `ssl` / `none`) and is enabled once `FREETOKEN_SMTP_HOST` and `FREETOKEN_SMTP_FROM` are set; links in emails are built from `FREETOKEN_CONSOLE_PUBLIC_URL`.

## Observability (/metrics, access logs, alerts)

- **Prometheus metrics `/metrics`**: both the data plane (`FREETOKEN_ADDR/metrics`) and the control plane (`FREETOKEN_CONSOLE_ADDR/metrics`) expose metrics in Prometheus text format (no third-party dependencies, `internal/metrics`):
  - HTTP: `freetoken_http_requests_total{plane,method,route,status}`, `freetoken_http_request_duration_seconds_sum/count{plane,route}`, `freetoken_http_response_bytes_total{plane}` (`route` uses the chi route template to avoid cardinality explosion from raw paths).
  - Gateway: `freetoken_usage_events_total{provider,model,status}`, `freetoken_tokens_total{provider,model,kind}`, `freetoken_cost_micro_total{provider,model}`, `freetoken_upstream_errors_total{provider,code}`, `freetoken_billing_errors_total{op}` (wallet settlement/release, usage persistence or stale-hold reclamation failures after retries; also logged as errors).
  - Persistent request logs: `freetoken_request_logs_dropped_total` (records lost to queue overflow or batch DB write failures — investigate if it grows) and `freetoken_request_logs_queue_depth` (current buffered queue depth).
  - Alerts: `freetoken_alerts_total{rule,severity}`, `freetoken_alerts_last_fired_timestamp_seconds{rule}`.
  - DB live gauges (refreshed on each scrape): `freetoken_users_total`, `freetoken_api_tokens_active`, `freetoken_providers_enabled`, `freetoken_models_enabled`, `freetoken_payment_orders_pending`, `freetoken_usage_requests_24h`, `freetoken_usage_errors_24h`.
- **Structured access logs**: every request on both planes emits one JSON `http_request` line (slog) after completion: `plane`, `method`, `path`, `route`, `status`, `bytes`, `duration_ms`, `ip`, `request_id`, `user_agent`; streaming responses (SSE) keep `http.Flusher` working.
- **Alert rules** (`internal/alerts`):
  - `upstream_key_invalid` (critical): fired when the gateway receives a 401/403 from an upstream and marks that upstream API key `invalid` (labels: `provider`, `key_id`, `http_status`, cooldown 1h).
  - `quota_exhausted` (warning): fired when a platform plan quota is exhausted (`kind=platform`), the wallet balance is insufficient (`kind=wallet`) or all RPM/TPM/TPD quotas of an upstream API key are exhausted (`kind=upstream_key`) (cooldown 10–15 minutes).
  - `upstream_5xx_spike` (critical): a background monitor checks the last 5-minute window every minute and fires when a single channel has ≥ 5 requests, ≥ 5 upstream 5xx and a 5xx ratio ≥ 25% (per-channel cooldown 10 minutes).
  - Each alert is also written to the structured `alert fired` log, counted in `/metrics`, kept in memory (latest 200, `GET /api/admin/alerts`, console **Alerts** page) and, when `FREETOKEN_ALERT_WEBHOOK_URL` is set, POSTed as JSON `{id, rule, severity, message, labels, fired_at}` (with the `X-Freetoken-Alert: <rule>` header). When SMTP is enabled and `FREETOKEN_ALERT_EMAILS` is non-empty, an email is also sent asynchronously to all recipients with subject `[freetoken][<severity>] <rule>`.
  - Health-sweep alerts: when a scheduled sweep finds an upstream API key newly turned `invalid`, it fires `upstream_key_invalid` with `source=health_check` in labels (30m cooldown).
- **Optional `/metrics` authentication**: when `FREETOKEN_METRICS_TOKEN` is set (≥ 8 chars, no whitespace), both `/metrics` endpoints require `Authorization: Bearer <token>` or `?token=<token>` (constant-time comparison); missing or wrong credentials return `401 metrics_unauthorized`. Health sweeps also export `freetoken_health_checks_total{provider,status}`, `freetoken_health_keys_total`, `freetoken_health_keys_ok` and `freetoken_health_keys_invalid`.

## Health sweeps, billing exports & invoices, embeddings and request logs (P1)

- **Scheduled upstream API key health sweeps (`internal/health`)**: a background loop probes every enabled, non-revoked upstream API key (reusing Test's `GET {base}/models`) every `FREETOKEN_HEALTH_INTERVAL` (default `15m`, range 1m–24h; set to `0` / `off` / `disabled` to disable the ticker). Key statuses are refreshed, every probe is stored in `upstream_key_checks` (latency + detail), and newly `invalid` keys trigger `upstream_key_invalid` (30-minute cooldown). The admin console gains a **Health** page:
  - `GET /api/admin/health` returns the last sweep report `last`, the latest 100 check rows `checks`, `interval_seconds` and `enabled`.
  - `POST /api/admin/health/check` runs a sweep immediately (re-entrancy guarded, 2-minute overall timeout) and writes a `health.check` audit entry.
- **Billing CSV exports and invoices (migration `0015_p1_p2`)**:
  - User CSV exports (UTF-8, `Content-Disposition: attachment`, exact 6-decimal USD amounts):
    - `GET /api/usage/export?days=30` exports personal usage for the last `days` days (1–365, up to 50k rows).
    - `GET /api/wallet/export` exports the full wallet ledger (up to 50k rows).
    - `GET /api/orders/export` exports the user's payment orders (up to 10k rows).
  - Admin CSV exports: `GET /api/admin/usage/export` (accepts `days`, `user_id`, `model`, `provider`, `status`, `error_code` etc.) and `GET /api/admin/orders/export?status=paid`.
  - Invoices (`invoices` table, unique `invoices_order_key` per order):
    - Only `paid` orders qualify: `POST /api/orders/{id}/invoice` with JSON `title` (required), `tax_id` (optional) and `email` (required). Repeating the request for the same order is idempotent and returns the existing invoice with `existing: true`. Numbers look like `INV-YYYYMMDD-XXXXXXXX`.
    - `GET /api/invoices`, `GET /api/invoices/{id}` and `GET /api/invoices/{id}/download` (a self-contained, printable HTML invoice — save/print to PDF from the browser — with all user-supplied fields HTML-escaped; accessible by the owner or an admin).
    - Admin: `GET /api/admin/invoices?status=issued&limit=&offset=` (includes user emails) and `POST /api/admin/invoices/{id}/void` (stamps `voided_at` and renders `VOID` on the HTML).
- **`/v1/embeddings` and full `/v1/models` fields**:
  - `POST /v1/embeddings` (also tolerates `/embeddings`): the OpenAI adapter implements the optional `EmbeddingAdapter` interface to forward upstream `/embeddings` (`model` rewritten to upstream `model_id`; string, string-array and token-array inputs supported, with input token estimation). Candidates must be enabled with `Capabilities.Embedding` set (toggle in Models admin; Anthropic/Gemini native embedding adapters are not yet implemented). It reuses the full chat pipeline: quota reservation, wallet hold/settle (billed on input tokens only), key rotation and pre-first-byte 429/5xx cooldown fallback, and returns `X-Request-Id` / `X-Provider` / `X-Model` headers.
  - `GET /v1/models` now includes `parent`, `permission` alongside the standard fields plus extension fields `context_window`, `capabilities` (`chat`/`tools`/`vision`/`embedding`) and `pricing` (`free` plus `input_micro`/`output_micro`/`cache_read_micro`/`cache_write_micro`).
- **Persistent request logs with search**: the access-log middleware records user ID, model/provider and error code via `metrics.NoteRequest`, and after each request `internal/requestlog.Writer` (4096-slot buffered channel, flushed every 100 rows or 2 seconds, drained on graceful shutdown) batch-inserts into `request_logs` asynchronously without blocking requests. Only paths and route templates are stored — never query strings or bodies. The admin console gains a **Request logs** page (`GET /api/admin/request-logs`): filters by `hours` (default 24, 1–2160) or RFC3339 `since`/`until`, `plane`, `method`, `status`, `route`, `user_id`, `provider_id`, `model_id`, `error_code` and keyword `q` (ILIKE over path/route/user_agent/model_id), with pagination and `planes`/`routes`/`methods` dropdown options for the window.

## China region (`cn`) opened (P2-5)

- `FREETOKEN_REGION` accepts `global` (default) or `cn`; new user registrations persist this value in `users.region`.
- Choosing `cn` enables all console features, `/v1` endpoints, payments and billing without extra regional gating. For direct connectivity from mainland China, point channel base URLs at reachable upstreams and unset `FREETOKEN_UPSTREAM_PROXY`.

## Admin console (administrators)

Create or promote an administrator with the CLI (`role=admin`), then sign in to the console to see the **ADMIN** section in the sidebar:

```bash
freetoken admin create -email admin@example.com -password 'a-strong-passphrase'
```

Implemented so far (stages A + B + C + P0 + P1/P2):

- **Channels**: channel management is onboarding upstream LLM resources (brand vendors or third-party relays). Create/edit an upstream vendor (`id`, name, protocol openai/anthropic/gemini, HTTPS base URL, free-tier notes, enable/disable); saving refreshes the egress domain allowlist immediately so the channel is routable at once; disabling a vendor removes it from `/v1/models` and candidates immediately.
  - **Add channel wizard (3 steps)**: ① fill channel info and API base → `POST /api/admin/providers`; ② add an upstream API key (`POST /api/admin/providers/{id}/keys`); ③ click **Fetch models from /models** to pull upstream models (using the saved upstream key). When the upstream `/models` response includes pricing, each model is tagged **free / paid** (e.g. OpenRouter's `pricing.prompt`/`pricing.completion`, or a `:free` suffix; vendors that only return model ids show `—` and must be marked manually in Models); the header summarises free/paid counts and **Add** sets `is_free` accordingly. You can also type ids into **Manual model ids** (one per line or comma-separated) and batch-create models with priority/input-output prices/`is_free`. Onboarding can still be completed manually if fetching fails. Existing channels can manage keys and fetch more models in the **Upstream API keys** and **Fetch models from upstream** cards below.
- **Upstream API key pool**: administrators register platform-held upstream keys per channel (stored in a separate encryption domain, UI shows only the `••••` tail); this is the only supply for all platform model requests. Candidate selection: `upstream key rotation (least recently used first) → switch to the next key/channel after failure cooldown`. Platform traffic is constrained by two quota layers — per-key, per-model RPM/RPD/TPM/TPD and the user's plan platform quota. Supports per-key health probe (Test), enable/disable, rename, **Model filter** and revoke; a bad key (upstream 401/403) is automatically marked `invalid` and removed from rotation, a 429 marks it `rate_limited` with a cooldown, and the remaining keys keep serving. **Model filter** binds a key to specific upstream models: comma-separated model IDs, `prefix*` for prefix matching (e.g. `kimi-*`), empty means the key serves all models of the channel; routing (including capability Probe) only pairs a model with keys whose filter matches, avoiding 404/403 noise from the wrong key. Overview shows the user's platform usage for the day. There is no global switch: the upstream key pool is the only supply — revoke/disable keys or disable the channel to take models offline.
- **Models**: the data source of the model square; filter by vendor/group/keyword, create/edit a model's **Public ID (alias; new Public ID column, searchable by alias)**, display name, capabilities (chat/tools/vision/embedding), context, priority, upstream quotas (RPM/RPD/TPM/TPD), free flag (display/pricing hint only), enable/disable, pricing and discount, group (see previous section); model rows offer **Probe** (sends tiny chat/tools/vision requests to the real upstream and backfills capability declarations; `apply=true` writes them back), **Delete** (permanently deletes the model and its special discounts; usage/wallet history keeps numeric references; `model_id` can be recreated afterwards); `Fetch models from upstream` pulls upstream `/models` with a temporary or registered upstream API key and adds them one by one; response entries are `{id, free, tools?, vision?}` where `free` is `true`/`false` (when upstream provides pricing) or omitted (unknown), and `tools`/`vision` come from OpenRouter-style `supported_parameters` / `input_modalities` metadata; saved rows show badges and prefill on Add.
- **Model onboarding self-check**: each model row has a **Self-check** button (`GET /api/admin/models/{id}/selfcheck`) that runs the whole onboarding chain once and reports each item with a fix hint: model enabled → channel exists/enabled/protocol supported → egress address allowed by policy → an upstream key covers the model (respecting `model_filter`) → live chat/tools/vision probes (reusing Probe internally, no wallet charge, no quota consumed) → declared capabilities match probe results (mismatch yields warn with a one-click Probe+apply hint) → temperature whitelist → pricing. Each item is `ok` / `warn` / `fail`; `ok=true` when no item fails; failed items carry a `hint` telling you which page to change what.
- **Model parameter quirks (declarative)**: `models.quirks` declares upstream restrictions, currently a **temperature whitelist** (`temperature_allowed`, e.g. Kimi only accepts `0, 0.6, 1`): a request temperature outside the whitelist is **snapped** to the nearest allowed value (ties pick the lower one), the `X-Freetoken-Quirks` response header records the rewrite (e.g. `temperature 0.7 -> 0.6`), and the gateway no longer waits for an upstream 400. On request failure the error body includes an `attempts` array (each candidate key's `error_code`, upstream `detail`, `latency_ms`) and `detail` (the exact quota limit hit, e.g. `RPM: 10 requests/min on the free plan`) so clients and troubleshooting can pinpoint the root cause directly.
- **Groups / Special discounts / Users**: see "Billing, wallet and model square (stage C)" above.
- **Online wallet balance top-ups**: the **Billing** page always shows a *Top up wallet* card with $10 / $25 / $50 / $100 presets and a custom amount input (per-order range **$1 to $10,000**, independent of plan prices). Create one with `POST /api/orders` body `{"kind":"wallet","amount_micro":N,"provider":"usdt"}` (`payment_orders.kind='wallet'`, `plan='wallet'`, migration `0017_wallet_topup`). Once confirmed on-chain (confirmation depth enforced) or by WeChat callback—or marked paid manually by an admin on the Orders page—the order credits `user_wallets.balance_micro` and `total_recharged_micro` in the same transaction and writes a `wallet_ledger` entry (`kind='recharge'`, `request_id` bound to the order UUID with a partial unique index preventing double credit), **without changing the user's plan**. Invoices describe it as "freetoken wallet balance top-up". When no payment provider is configured the card stays visible with a setup hint and disabled checkout buttons. `GET /api/plans` additionally returns top-level `methods` and `topup` (`min_micro`, `max_micro`, `presets_micro`, `available`), and `payments_enabled` reflects whether any payment method is configured.
- **Orders and self-service plan upgrades**: users buy `plus` / `pro` / `team` on the **Billing** page's *Plans & upgrade* card (30 days per order; renewing the same plan extends the existing expiry by 30 days). Three payment families are supported (orders are priced in USD: `amount_micro` is micro-USD, `currency = USD`): **WeChat Pay Native QR** (`POST /api/orders` returns `code_url` and a server-rendered QR image; WeChat only settles in CNY, so the amount is converted with `FREETOKEN_WECHAT_CNY_RATE` and returned as `payment.pay_amount` / `payment.currency = CNY`; supports active polling `POST /api/orders/{id}/check` and the `POST /api/payments/wechat/notify` callback, which is first decrypted with the API v3 key and then re-confirmed via the signed query API before activation), **TRC20 USDT / USDC transfers** (converted with `FREETOKEN_CRYPTO_USDT_RATE`, each pending order carries a unique micro-unit offset for exact on-chain matching; settled after checking `to` address, contract and exact amount via TronGrid) and **ERC20 USDT / USDC transfers** (`usdt_erc20` / `usdc_erc20`, see below). Order states `pending → paid / expired / cancelled`; `payment_events` records settled events (idempotent); when a plan expires the effective plan falls back to `free` (`users.plan_expires_at`). Administrators see all orders on the **Orders** page and can *Mark paid* a pending order manually (e.g. when the explorer API is unavailable).
- **ERC20 payments and admin-enforced 2FA (P2)**:
  - **ERC20 USDT / USDC**: setting `FREETOKEN_CRYPTO_ERC20_ADDRESS` (a `0x` + 40 hex Ethereum address, independent of the TRC20 `FREETOKEN_CRYPTO_ADDRESS`; both can be enabled together) adds `usdt_erc20` / `usdc_erc20` checkout methods (contracts `0xdAC17F958D2ee523a2206206994597C13D831ec7` and `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48`, both 6 decimals). Checks match the receiving address, contract, exact micro-unit amount (including the unique micro offset), timestamp (not earlier than 2 minutes before order creation) and **block confirmations** (default ≥ 12), then settle idempotently (crediting the wallet or activating the plan depending on order `kind`). Two verification channels are supported:
    - **Native Ethereum JSON-RPC (keyless, default)**: queries `Transfer(address,address,uint256)` events via `eth_getLogs` (filtered by recipient topic and contract), reads block timestamps via `eth_getBlockByNumber` and chain height via `eth_blockNumber`. Used whenever `FREETOKEN_CRYPTO_ERC20_RPC_URL` is non-empty; defaults automatically to the public node `https://ethereum-rpc.publicnode.com` when neither `FREETOKEN_CRYPTO_ERC20_API_URL` nor `FREETOKEN_CRYPTO_ERC20_API_KEY` is set.
    - **Etherscan-compatible API (requires key)**: used when `FREETOKEN_CRYPTO_ERC20_API_KEY` is set or `FREETOKEN_CRYPTO_ERC20_API_URL` is explicitly provided (default `https://api.etherscan.io/v2/api`; legacy Etherscan V1 is deprecated) and `FREETOKEN_CRYPTO_ERC20_RPC_URL` is empty. Uses `module=account&action=tokentx`, auto-appends `chainid=1` on Etherscan V2 and preserves custom URL query parameters.
  - **Chain confirmations and unique payment amounts (hardening)**: TRC20 order checks additionally verify `token_info.address` against the expected contract, 6 decimals, and—via `/wallet/getnowblock` and `/wallet/gettransactioninfobyid`—the execution receipt (`receipt.result` empty or `SUCCESS`) and confirmation depth (default ≥ 19); orders stay `pending` until confirmed. Pending crypto orders are protected by a partial unique index on `(provider, pay_address, crypto_amount) where status = 'pending'`, and concurrent orders colliding on an offset automatically retry with a new amount, order ID and merchant order number.
  - **Admin-enforced 2FA**: with `FREETOKEN_ADMIN_REQUIRE_2FA=true`, an admin must have TOTP enabled **and a session that completed 2FA verification** (`sessions.totp_verified = true`) to access any `/api/admin/*` endpoint. Admins without TOTP, or using password-only sessions (including sessions created before 2FA was enabled), receive `403 admin_2fa_required`. `/api/me` and `/api/summary` expose `session_totp_verified`, and the frontend gate either links to **Account** to enable 2FA or prompts signing out to sign back in with an authenticator code. `/api/auth/2fa/*` sits outside the admin route group, so enrolling 2FA itself is never locked out.
- **Usage & logs**: a global usage page in the ADMIN section (`GET /api/admin/usage`, admins only). Filters: `days` (1–90, default 7), `user_id`, `model`, `provider`, `status` (`ok` / `error` / a specific status), `error_code`, `request_id`, plus `limit` / `offset` pagination. The response contains `summary` (requests, ok/error counts, input/output tokens, cost, average latency), `series` (daily UTC request/error series, rendered as green ok / red error bars), `by_model` / `by_provider` / `by_user` (top 20 aggregates), `error_reasons` (failure distribution by `status + error_code`), `events` (request log rows with user email, newest first) and the selectable `models` / `providers` / `statuses` / `error_codes` options for the window.
- **Audit log**: the latest 100 administrator actions (`admin.provider.*` / `admin.model.*` / `admin.group.*` / `admin.discount.*` / `admin.user.*`, etc.).
- **Seed never overwrites admin edits**: `providers` / `models` gained `origin` and `admin_locked`; rows edited or created by an administrator are kept as-is on startup seed, untouched built-in rows still follow code updates.
- All admin APIs live under the control plane `/api/admin/*`, require a `role=admin` session (non-admins get 403 `admin_required`), and every change is written to `audit_logs`.

## Environment variables

| Variable | Default | Description |
| --- | --- | --- |
| `FREETOKEN_ENV` | `production` | `development` / `production` |
| `FREETOKEN_ADDR` | `:8080` | Data plane listen address |
| `FREETOKEN_CONSOLE_ADDR` | `127.0.0.1:8081` | Control plane listen address; a non-loopback address in production requires `FREETOKEN_CONSOLE_EXPOSE=true` |
| `FREETOKEN_CONSOLE_EXPOSE` | `false` | Confirms the control plane is protected by a private network or reverse proxy |
| `FREETOKEN_DATABASE_URL` | required | Only `postgres://` / `postgresql://` |
| `FREETOKEN_MASTER_KEY` | required | base64 32 bytes, generated by `freetoken genkey`; all-zero keys are rejected |
| `FREETOKEN_COOKIE_SECURE` | `true` in production | `false` in production fails startup |
| `FREETOKEN_ALLOWED_ORIGINS` | empty | Extra allowed Origins for the control plane (comma-separated) |
| `FREETOKEN_REGION` | `global` | `global` / `cn`; both are open and stored in new users' `region` column, with no feature restrictions by region |
| `FREETOKEN_SESSION_TTL` | `168h` | Session lifetime, 1h–2160h |
| `FREETOKEN_UPSTREAM_TIMEOUT` | `90s` | Upstream request timeout, 5s–10m |
| `FREETOKEN_MAX_BODY_BYTES` | `1048576` | `/v1` request body limit |
| `FREETOKEN_SEED_CATALOG` | `true` | Upsert the built-in catalog on startup |
| `FREETOKEN_ALLOW_PRIVATE_EGRESS` | `false` | Development only; enabling it in production fails startup |
| `FREETOKEN_SIGNUP_BONUS_MICRO` | `0` | Wallet credit granted on signup (micro-USD, 1 USD = 1,000,000; range 0–1,000,000,000,000, i.e. up to $1,000,000); 0 disables |
| `FREETOKEN_UPSTREAM_PROXY` | empty | Route upstream calls through a proxy (`http://`, `https://`, `socks5://`, `socks5h://`). For hosts that cannot reach Groq/Cerebras directly; DNS resolution and IP validation are then done by the proxy, while the vendor domain allowlist, HTTPS and no-redirect policy still apply |
| `FREETOKEN_TRUST_PROXY` | `false` | Whether to trust `X-Forwarded-For` |
| `FREETOKEN_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `FREETOKEN_PLAN_PRICES` | `plus=29,pro=99,team=299` | Self-service plan prices (USD per 30 days), e.g. `plus=29.9,pro=99,team=299` |
| `FREETOKEN_WECHAT_MCHID` / `FREETOKEN_WECHAT_APPID` / `FREETOKEN_WECHAT_SERIAL_NO` | empty | WeChat Pay v3 merchant ID, app ID, merchant certificate serial; WeChat Pay is enabled once these and the three below are all set |
| `FREETOKEN_WECHAT_API_V3_KEY` | empty | WeChat Pay API v3 key (32 bytes) used to decrypt callbacks |
| `FREETOKEN_WECHAT_PRIVATE_KEY_FILE` | empty | Path to the merchant API private key PEM (`apiclient_key.pem`) |
| `FREETOKEN_WECHAT_NOTIFY_URL` | empty | WeChat Pay callback URL (public HTTPS, `https://<host>/api/payments/wechat/notify`) |
| `FREETOKEN_WECHAT_API_BASE` | `https://api.mch.weixin.qq.com` | WeChat Pay API base URL (can point to a mock in tests) |
| `FREETOKEN_WECHAT_CNY_RATE` | `7.2` | WeChat Pay settles in CNY only; CNY per 1 USD used to convert a USD order into the CNY amount WeChat charges |
| `FREETOKEN_CRYPTO_ADDRESS` | empty | TRC20 receiving address (TRON address starting with T); enables USDT/USDC payments when set |
| `FREETOKEN_CRYPTO_USDT_RATE` | `1.0` | USD per 1 USDT/USDC (used to compute the amount due) |
| `FREETOKEN_CRYPTO_TRONGRID_URL` | `https://api.trongrid.io` | TronGrid API base URL (for querying TRC20 transfers) |
| `FREETOKEN_CRYPTO_TRON_API_KEY` | empty | TronGrid API key (optional, higher query limits) |
| `FREETOKEN_CRYPTO_ERC20_ADDRESS` | empty | ERC20 receiving address (`0x` + 40 hex); enables `usdt_erc20` / `usdc_erc20` payments when set |
| `FREETOKEN_CRYPTO_ERC20_API_URL` | `https://api.etherscan.io/v2/api` | Etherscan-compatible API base URL (used only when `FREETOKEN_CRYPTO_ERC20_RPC_URL` is empty) |
| `FREETOKEN_CRYPTO_ERC20_RPC_URL` | `https://ethereum-rpc.publicnode.com` when no API key and no explicit `API_URL` | Ethereum JSON-RPC node URL (when non-empty, keyless `eth_getLogs` verification is used) |
| `FREETOKEN_CRYPTO_ERC20_API_KEY` | empty | Etherscan API key (recommended to avoid public rate limits) |
| `FREETOKEN_CRYPTO_TRC20_CONFIRMATIONS` | `19` | Minimum block confirmations before a TRC20 order settles (0–100000; use 0 only for local development/tests) |
| `FREETOKEN_CRYPTO_ERC20_CONFIRMATIONS` | `12` | Minimum block confirmations before an ERC20 order settles (0–100000; use 0 only for local development/tests) |
| `FREETOKEN_CONSOLE_PUBLIC_URL` | `http://127.0.0.1:8081` | Public console URL used to build links in verification / password reset emails (e.g. `https://console.example.com`) |
| `FREETOKEN_SMTP_HOST` / `FREETOKEN_SMTP_FROM` | empty | SMTP host and sender; email delivery (verification, forgot password) is enabled once both are set. If `FROM` is empty and `USER` is an email address, `USER` is used |
| `FREETOKEN_SMTP_PORT` | `587` | SMTP port (1–65535; implicit TLS usually uses 465) |
| `FREETOKEN_SMTP_USER` / `FREETOKEN_SMTP_PASS` | empty | SMTP credentials; no auth when `USER` is empty |
| `FREETOKEN_SMTP_TLS` | `starttls` | `starttls` / `ssl` (implicit TLS) / `none` |
| `FREETOKEN_ALERT_WEBHOOK_URL` | empty | Alert webhook URL (http/https); every alert is POSTed as JSON to this address when set |
| `FREETOKEN_ALERT_EMAILS` | empty | Comma-separated alert email recipients (each must contain `@`); requires SMTP to be enabled to actually send |
| `FREETOKEN_METRICS_TOKEN` | empty | `/metrics` scrape token (≥ 8 chars, no whitespace); when non-empty, Bearer token or `?token=` is required |
| `FREETOKEN_HEALTH_INTERVAL` | `15m` | Scheduled upstream API key health-sweep interval (1m–24h); `0` / `off` / `disabled` disables the background ticker (manual runs still work) |
| `FREETOKEN_ADMIN_REQUIRE_2FA` | `false` | When `true`, admins must enable TOTP 2FA and have a 2FA-verified session, otherwise `/api/admin/*` returns 403 `admin_2fa_required` |

## Project layout

```
cmd/freetoken/          single binary entry: serve / migrate / seed / admin / genkey
cmd/devdb/              PostgreSQL 18 launcher for local development without Docker
cmd/smoke/              real-upstream smoke tool (through the upstream key pool, per-vendor check via /v1/models)
internal/config/        env loading and strict validation
internal/db/            pgx connection, embedded SQL migrations, usage partition maintenance
internal/store/         all SQL access (users/sessions/upstream keys/tokens/quotas/usage/audit/groups/pricing/wallet)
internal/vault/         KEK → platform subkey → upstream API key AES-256-GCM envelope encryption
internal/auth/          argon2id passwords, email/password validation, token generation and hashing
internal/catalog/       vendor/model types + Top 10 seed (37 models)
internal/upstream/      openai / anthropic / gemini protocol adapters (SSE normalisation)
internal/gateway/       candidate routing, quota reservation, cooldown, failure classification and fallback, probing, billing holds and settlement
internal/egress/        egress guard: domain allowlist, DNS→IP validation, no redirects
internal/httpapi/       data plane /v1 (Bearer ft_ auth, SSE passthrough, chat/embeddings, accounting)
internal/console/       control plane /api + embedded console static assets (model square / billing & invoices / CSV exports / health / request logs / admin APIs)
internal/health/        scheduled and manual upstream key health sweeps (history, alerts and metrics)
internal/requestlog/    async batched request-log writer (request_logs table)
internal/alerts/        alert rules, cooldown dedup, webhook and email notification callbacks
internal/mailer/        SMTP mail delivery (verification / password reset, alert emails)
internal/plans/         plan limits (free / plus / pro / team)
internal/ratelimit/     fixed-window rate limits (login, signup)
migrations/             embedded SQL migrations (embed.FS)
web/                    embedded console (web/dist/index.html)
scripts/smoke.sh        smoke script entry
docs/                   technology selection & security audit report, design v1 (BYOK architecture is deprecated, see the revision note)
```

## Security design highlights

- **Upstream API key encryption**: `FREETOKEN_MASTER_KEY` (KEK) exists only in the environment; upstream API keys are stored encrypted with AES-256-GCM under a KEK-derived platform subkey (`freetoken/platform-credential/v1`) with AAD bound to `upstreamAPIKeyID|providerID`, so moving ciphertext to another key/vendor cannot decrypt it; APIs only return the `••••` tail and plaintext never touches the database.
- **TOTP secret encryption at rest**: TOTP secrets are encrypted with AES-256-GCM under a separate domain-separated subkey (`freetoken/totp-secret/v1`), prefixed `enc:v1:`, with AAD bound to `totp-user|<userID>` so database dumps or row swaps cannot reuse them. Plaintext secrets from before the upgrade are transparently re-encrypted via compare-and-swap on next use.
- **Passwords and sessions**: argon2id (m=65536, t=1, p=4) + weak-password blacklist; unknown accounts still run one hash to equalise timing; session tokens are stored as SHA-256 only; cookies are `HttpOnly + Secure + SameSite=Lax`.
- **Account security**: changing the password keeps the current session and revokes others, resetting revokes all sessions; email tokens / 2FA challenges / recovery codes are stored only as SHA-256 or hash digests, single-use and time-limited; forgot-password responses do not reveal whether an email exists; enabling TOTP requires password + code, disabling requires password + TOTP/recovery code; 2FA challenge attempt claims and challenge consumption are atomic, and TOTP time steps increase monotonically to block replay. Wallet holds are reconciled atomically to each candidate's price before every actual upstream call (free candidates release any prior hold; insufficient funds only skip that paid candidate so free fallbacks still work); settlement/release/usage-persistence failures retry 3 times and record error logs plus the `freetoken_billing_errors_total` metric, while a background task reclaims holds older than 2 hours every 10 minutes.
- **Web and export hardening**: console responses carry a `Content-Security-Policy` whose `script-src` allows only exact SHA-256 hashes of the embedded inline script(s) (no script `'unsafe-inline'`), plus `Strict-Transport-Security` on TLS requests or in production. The data plane never blindly trusts `X-Forwarded-For` (chi `middleware.RealIP` removed); access logs follow `FREETOKEN_TRUST_PROXY` just like the console, preventing spoofed audit IPs. CSV exports prefix `'` on non-numeric cells starting with `= + - @` or Tab/CR to block spreadsheet formula injection. Upstream error details are redacted for `sk-*`, `Bearer *`, `?key=`, `api_key=` and similar credential patterns before truncation and before being returned to callers.
- **Streaming and diagnostics safety**: each upstream stream read is bounded by `FREETOKEN_UPSTREAM_TIMEOUT` as an **idle timeout** (closes the stalled connection and records `upstream_stream_timeout` without imposing a wall-clock cap on active streams). `FREETOKEN_DEBUG_SSE=1` is force-ignored when `FREETOKEN_ENV=production`; in development, dump directories are created `0700` and files written `0600`.
- **Multi-instance rate-limit boundary**: in-process login/registration/2FA limiters and upstream key cooldowns are per-instance in-memory state and are not shared across replicas. Production startup logs a warning about this; for multi-replica deployments enforce shared rate limits at the ingress/gateway or use sticky routing for the console.
- **Observability**: access logs and persisted `request_logs` record only paths and route templates, never query strings, bodies or tokens; `/metrics` contains no secret plaintext (upstream keys appear only as the alert label `key_id` and the masked `key_hint` in logs) and supports Bearer/query token auth via `FREETOKEN_METRICS_TOKEN` (constant-time comparison); alert webhooks and emails are sent asynchronously and only log failures. Invoice HTML escapes every user input (title, tax ID, email) against XSS; admin-enforced 2FA never blocks the 2FA enrollment endpoints themselves.
- **CSRF**: every write on the control plane requires `X-Requested-With: freetoken` and validates that `Origin` matches the Host/allowlist.
- **SSRF protection**: egress is limited to registered channel domains; a custom `DialContext` validates the IP after DNS resolution and rejects loopback, private, link-local, cloud metadata, CGNAT, NAT64/6to4-mapped addresses; redirects are never followed.
- **Fallback boundaries**: retry the next candidate on 429/5xx/timeout only before the first byte; 401/403 marks the upstream key `invalid` and removes it from rotation; streaming responses are never retried once output has started.
- **Multi-tenant isolation**: every token/usage/wallet query is scoped by `user_id`; cross-user access returns 404. Upstream keys are visible to administrators only (tail only); regular users have no entry point for upstream credentials.
- **Strict config validation**: production forbids non-loopback control plane, `FREETOKEN_COOKIE_SECURE=false`, private egress, non-Postgres connection strings and weak/all-zero master keys.

## Tests

```bash
go test ./... -timeout 15m
```

- Pure unit tests: `config` (including confirmation settings), `vault` (upstream key and TOTP secret envelope encryption), `auth` (including TOTP RFC 6238 vectors), `upstream`, `egress`, `metrics` (metric rendering, label escaping, access-log middleware and SSE Flusher passthrough), `payments` (chain block-height parsing and amount offset allocation), `console` (CSV formula neutralization, CSP hash and HSTS), `alerts` (cooldown suppression and expiry pruning), `httpapi` (stream idle watchdog and production debug-dump block), `requestlog` (queue overflow drop metrics)
- End-to-end tests (`internal/e2e`): spin up real PostgreSQL 18 with `embedded-postgres` + `httptest` mock upstreams, covering signup/login/CSRF, upstream key encryption and tenant isolation, plan limits, streaming and non-streaming, 429 fallback and cooldown, upstream key invalidation, token revocation, usage ledger; stage C added `TestStorePricingBilling` (groups/discount override chain/cost arithmetic including cache prices and fallback/`hold-settle-refund-expiry reclaim`/user management), `TestBillingPlatformModel` (model square, hold and 402, cache token settlement snapshot, release on failure, signup bonus), `TestAdminBilling` (group/discount/user admin APIs, self-ban and last-admin guards, wallet recharge/adjust, cache price PATCH validation, audit), `TestPlatformServableDecoupled` (paid model with `is_free=false` served from the upstream pool and settled by wallet, invisible/404 after disabling, admin PATCH toggle persists), `TestPlatformPool` (upstream key CRUD/encryption/probe/bad-key failover/audit), `TestModelPublicAlias` (public alias: same alias across channels listed once in `/v1/models`, priority routing and fallback on disable/priority change, cross-channel fallback on upstream 429, direct `provider/model_id`, alias validation and clearing, model square publishes only models with `public_id` and leaks no channel/upstream key), `TestAccountSecurityFlow` (email verification, password change with other-session revocation, forgot/reset password, TOTP 2FA setup/enable/login challenge/recovery codes/disable, with an embedded mock SMTP verifying real delivery), `TestAdminUsageExplorer` (admin global usage: time window, user/model/channel/status/error code/request_id filters, aggregates and failure distribution, pagination, validation and permissions), `TestObservabilityMetricsAlertsAndAccessLogs` (both-plane `/metrics`, route-template counters, the three alert rules upstream key invalid / quota exhausted / upstream 5xx spike, webhook delivery and dedup cooldown, admin alert list permissions), `TestEndToEndPlatformFlow` (full platform-mode flow, including `cmd/smoke`); P1/P2 adds `TestEmbeddingsAndModelsFields` (`/v1/embeddings` relay and billing, non-embedding model rejection, full `/v1/models` fields), `TestHealthInspectionScheduledAndManual` (scheduled/manual sweeps, persisted checks and new-invalid alerts), `TestBillingExportsAndInvoices` (user/admin CSV exports, paid-only check, invoice idempotency, HTML escaping and download, admin void), `TestRequestLogsPersistedAndSearchable` (`request_logs` persistence and filters), `TestERC20CryptoPayment` (ERC20 methods, wrong-amount/wrong-contract mismatch, exact-amount on-chain settlement and plan upgrade), `TestAdminRequire2FA` (forced 2FA 403 gate without locking `/2fa` routes), `TestAlertEmailsDeliveredViaSMTP` (mock SMTP receives alert emails), `TestMetricsTokenAuthentication` (both-plane 401/Bearer/query token checks) and `TestCNRegionRegistration` (`cn` region config and signup).
- Security audit P0/P1 regression tests: `TestGatewayFailoverBillingReconciliation` (hold reconciliation across free→paid and paid→free failover, free fallback still reachable when a paid candidate's balance is insufficient with zero leftover holds, and 402 leaving no holds), `TestCryptoOrderConcurrentAmounts` (16 concurrent crypto orders all receive distinct amounts), `TestTwoFAConcurrencyAndReplay` (40 concurrent wrong guesses capped at exactly 5, single winner on challenge consumption, TOTP time-step replay protection, and 10 concurrent HTTP correct-code verifications minting only one session). Also extended `TestAccountSecurityFlow`, `TestERC20CryptoPayment` (under-confirmed transfers stay pending), `TestPaymentsSelfServicePlanUpgrade`, `TestAdminRequire2FA` (pre-existing password-only session stays blocked) and `TestStorePricingBilling` (`AdjustWalletHold` deltas and `ChargeWallet` idempotency).
- The first e2e run downloads the embedded PostgreSQL binaries and takes about a minute.

## Known limitations and roadmap

- Free-tier quotas (RPM/RPD/TPM/TPD) in the catalog are snapshot data and need periodic review; there is no automatic background refresh yet.
- `openai`, `anthropic` and `gemini` protocol adapters are implemented, and `/v1/embeddings` plus the extended `/v1/models` fields are live; only the OpenAI protocol adapter forwards upstream embeddings so far (native Anthropic/Gemini embedding adapters and embedding Probe detection are not implemented yet — set the embedding capability on the model in admin).
- Public model IDs (`public_id` aliases) support cross-channel grouping and fallback under one alias, and the model square and model list sync automatically (models without an alias appear as `provider/model_id`); finer per-alias pricing/quotas are not implemented yet (prices and discounts still resolve per underlying `provider/model_id` row, and channels under one alias are priced individually).
- Online payment supports WeChat Pay Native, TRC20 USDT/USDC and ERC20 USDT/USDC; invoices can be issued, downloaded (self-contained printable HTML, not a tax-authority PDF/OFD and not auto-emailed) and voided, while automated refund flows are not implemented yet (administrators can handle adjustments manually).
- Accounts support password change, forgot-password reset, email verification (SMTP required), optional TOTP 2FA (with recovery codes) and admin-enforced 2FA; new-location login alerts and recovery-code regeneration are not implemented yet.
- Observability provides `/metrics` with optional token auth, structured access logs, persistent `request_logs` search, health-sweep metrics and alerts (gateway key invalid, health-check key invalid, quota exhausted, upstream 5xx spike) over webhook and email; alerts themselves are still kept only in process memory (latest 200, cleared on restart), and dedicated DingTalk/WeCom templates are not implemented.
- The admin console has a web UI (channels / upstream API keys / models / model groups / special discounts / users / orders & invoices / global usage with CSV export / persistent request logs / health sweeps / alerts / audit); billing supports holds, settlement and wallet ledger; plans support online self-service purchase (WeChat Pay Native / TRC20 USDT / USDC / ERC20 USDT / USDC). Both `global` and `cn` region values are accepted (stored as a user attribute only, without feature gating).

## License

This project is released under the [GNU Affero General Public License v3.0](LICENSE) (AGPL-3.0); the full terms are in the [LICENSE](LICENSE) file at the repository root.

- You are free to use, modify and distribute this software, including commercially.
- If you distribute a modified version, or provide the modified software as a network service, you must offer those users the complete corresponding source code (including your changes) under AGPL-3.0 section 13, and keep the original copyright and license notices.
- This software is provided "as is", without any express or implied warranty.

## More background

See [docs/开源Token聚合平台选型与安全审计.md](docs/开源Token聚合平台选型与安全审计.md), [docs/开发方案-v2-管理后台与平台渠道.md](docs/开发方案-v2-管理后台与平台渠道.md) and [docs/BYOK聚合平台-技术方案-v1.md](docs/BYOK聚合平台-技术方案-v1.md) (the BYOK / custom endpoint / feature-flag designs in the latter two have been superseded by the "upstream API key pool is the only supply" architecture and are kept for historical reference only; the docs are in Chinese).
