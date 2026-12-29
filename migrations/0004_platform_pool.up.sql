-- 0004_platform_pool: platform-hosted upstream keys, per-key upstream quota
-- windows and per-user platform quota windows.

create table if not exists platform_keys (
  id               uuid primary key,
  provider_id      text not null references providers(id) on delete cascade,
  label            text not null default '',
  key_ciphertext   bytea not null,
  key_nonce        bytea not null,
  key_fingerprint  bytea not null,
  key_hint         text not null default '',
  status           text not null default 'unknown'
                   check (status in ('unknown', 'ok', 'invalid', 'rate_limited', 'disabled')),
  enabled          boolean not null default true,
  last_checked_at  timestamptz,
  last_error_code  text,
  last_used_at     timestamptz,
  created_at       timestamptz not null default now(),
  revoked_at       timestamptz,
  unique (provider_id, key_fingerprint)
);
create index if not exists platform_keys_provider_idx on platform_keys (provider_id)
  where revoked_at is null and enabled;

create table if not exists platform_quota_windows (
  platform_key_id uuid not null references platform_keys(id) on delete cascade,
  model_key       text not null,
  window_kind     text not null check (window_kind in ('minute', 'day')),
  window_start    timestamptz not null,
  requests        int not null default 0,
  input_tokens    bigint not null default 0,
  output_tokens   bigint not null default 0,
  primary key (platform_key_id, model_key, window_kind, window_start)
);

create table if not exists user_platform_windows (
  user_id       bigint not null references users(id) on delete cascade,
  window_kind   text not null check (window_kind in ('minute', 'day')),
  window_start  timestamptz not null,
  requests      int not null default 0,
  input_tokens  bigint not null default 0,
  output_tokens bigint not null default 0,
  primary key (user_id, window_kind, window_start)
);

alter table usage_events add column if not exists platform_key_id uuid;
alter table usage_events add column if not exists route_source text;
