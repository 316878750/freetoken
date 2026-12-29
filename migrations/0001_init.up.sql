-- 0001_init: core schema for the BYOK free-model aggregation platform.
-- All timestamps are timestamptz. Secrets are only ever stored as ciphertext
-- (credentials) or hashes (tokens, sessions).

create table if not exists users (
  id              bigint generated always as identity primary key,
  email           text not null,
  password_hash   text not null,
  display_name    text not null default '',
  role            text not null default 'user' check (role in ('user', 'admin')),
  status          text not null default 'active' check (status in ('active', 'suspended', 'deleted')),
  region          text not null default 'global' check (region in ('cn', 'global')),
  plan            text not null default 'free' check (plan in ('free', 'plus', 'pro', 'team')),
  created_at      timestamptz not null default now(),
  last_login_at   timestamptz
);
create unique index if not exists users_email_lower_key on users (lower(email));

create table if not exists sessions (
  token_hash  bytea primary key,
  user_id     bigint not null references users(id) on delete cascade,
  ip          inet,
  user_agent  text not null default '',
  expires_at  timestamptz not null,
  created_at  timestamptz not null default now(),
  revoked_at  timestamptz
);
create index if not exists sessions_user_idx on sessions (user_id);

-- Per-user data encryption keys, wrapped by the master KEK. The KEK itself is
-- never stored in the database.
create table if not exists user_deks (
  user_id      bigint primary key references users(id) on delete cascade,
  wrapped_dek  bytea not null,
  kek_version  int not null default 1,
  created_at   timestamptz not null default now(),
  rotated_at   timestamptz
);

create table if not exists providers (
  id              text primary key,
  name            text not null,
  protocol        text not null check (protocol in ('openai', 'anthropic', 'gemini')),
  base_url        text not null,
  docs_url        text,
  tos_url         text,
  tos_status      text not null default 'caution' check (tos_status in ('allowed', 'caution', 'forbidden')),
  free_tier_note  text not null default '',
  enabled         boolean not null default true,
  updated_at      timestamptz not null default now()
);

create table if not exists models (
  id              bigint generated always as identity primary key,
  provider_id     text not null references providers(id) on delete cascade,
  model_key       text not null,
  display_name    text not null,
  capabilities    jsonb not null default '{}'::jsonb,
  context_window  int,
  is_free         boolean not null default true,
  quota           jsonb not null default '{}'::jsonb,
  quirks          jsonb not null default '{}'::jsonb,
  priority        int not null default 100,
  enabled         boolean not null default true,
  unique (provider_id, model_key)
);
create index if not exists models_model_key_idx on models (model_key) where enabled;

create table if not exists credentials (
  id               uuid primary key,
  user_id          bigint not null references users(id) on delete cascade,
  provider_id      text not null references providers(id),
  label            text not null default '',
  key_ciphertext   bytea not null,
  key_nonce        bytea not null,
  key_fingerprint  bytea not null,
  key_hint         text not null default '',
  status           text not null default 'unknown' check (status in ('unknown', 'ok', 'invalid', 'rate_limited', 'revoked')),
  enabled          boolean not null default true,
  last_checked_at  timestamptz,
  last_error_code  text,
  created_at       timestamptz not null default now(),
  revoked_at       timestamptz,
  unique (user_id, key_fingerprint)
);
create index if not exists credentials_user_idx on credentials (user_id) where revoked_at is null;

create table if not exists api_tokens (
  id            uuid primary key,
  user_id       bigint not null references users(id) on delete cascade,
  name          text not null,
  token_prefix  text not null,
  token_hash    bytea unique not null,
  rpm_limit     int,
  daily_limit   int,
  expires_at    timestamptz,
  last_used_at  timestamptz,
  revoked_at    timestamptz,
  created_at    timestamptz not null default now()
);
create index if not exists api_tokens_user_idx on api_tokens (user_id) where revoked_at is null;

-- Sliding-free fixed windows per credential and model. A window row is
-- incremented atomically with `ON CONFLICT ... WHERE used < limit`.
create table if not exists quota_windows (
  credential_id  uuid not null references credentials(id) on delete cascade,
  model_key      text not null,
  window_kind    text not null check (window_kind in ('minute', 'day')),
  window_start   timestamptz not null,
  requests       int not null default 0,
  input_tokens   bigint not null default 0,
  output_tokens  bigint not null default 0,
  primary key (credential_id, model_key, window_kind, window_start)
);

create sequence if not exists usage_events_id_seq;

create table if not exists usage_events (
  id             bigint not null default nextval('usage_events_id_seq'),
  user_id        bigint not null,
  api_token_id   uuid,
  credential_id  uuid,
  provider_id    text not null,
  model_key      text not null,
  request_id     uuid not null,
  input_tokens   int not null default 0,
  output_tokens  int not null default 0,
  latency_ms     int not null default 0,
  status         text not null,
  error_code     text,
  created_at     timestamptz not null default now(),
  primary key (id, created_at)
) partition by range (created_at);
create table if not exists usage_events_default partition of usage_events default;
create index if not exists usage_events_user_created_idx on usage_events (user_id, created_at desc);

create table if not exists payment_events (
  id            bigint generated always as identity primary key,
  provider      text not null,
  event_id      text not null,
  event_type    text not null,
  payload       jsonb not null,
  processed_at  timestamptz,
  unique (provider, event_id)
);

create table if not exists audit_logs (
  id             bigint generated always as identity primary key,
  actor_user_id  bigint,
  action         text not null,
  target_type    text,
  target_id      text,
  ip             inet,
  metadata       jsonb not null default '{}'::jsonb,
  created_at     timestamptz not null default now()
);
create index if not exists audit_logs_actor_created_idx on audit_logs (actor_user_id, created_at desc);
