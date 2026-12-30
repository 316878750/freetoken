-- 0008_drop_byok (down): restore the BYOK / custom-endpoint schema.

create table if not exists user_deks (
  user_id      bigint primary key references users(id) on delete cascade,
  wrapped_dek  bytea not null,
  kek_version  int not null default 1,
  created_at   timestamptz not null default now(),
  rotated_at   timestamptz
);

create table if not exists user_endpoints (
  id          uuid primary key,
  user_id     bigint not null references users(id) on delete cascade,
  name        text not null,
  base_url    text not null,
  models      jsonb not null default '[]'::jsonb,
  created_at  timestamptz not null default now(),
  updated_at  timestamptz not null default now(),
  check (char_length(name) between 1 and 60),
  check (jsonb_typeof(models) = 'array')
);
create index if not exists user_endpoints_user_idx on user_endpoints (user_id);

insert into providers (id, name, protocol, base_url, tos_status, enabled)
values ('custom', 'Custom (OpenAI-compatible)', 'openai', 'https://custom.invalid', 'allowed', false)
on conflict (id) do nothing;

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
  endpoint_id      uuid references user_endpoints(id) on delete cascade,
  unique (user_id, key_fingerprint)
);
create index if not exists credentials_user_idx on credentials (user_id) where revoked_at is null;
create index if not exists credentials_endpoint_idx on credentials (endpoint_id) where endpoint_id is not null;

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

alter table usage_events add column if not exists credential_id uuid;
alter table usage_events add column if not exists route_source text;

alter table models add column if not exists platform_servable boolean not null default true;
