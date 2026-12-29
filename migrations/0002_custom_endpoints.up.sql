-- 0002_custom_endpoints: per-user OpenAI-compatible endpoints (third-party
-- relays or self-hosted gateways). Credentials still live in `credentials`
-- and are sealed with the same envelope encryption; endpoint_id links them to
-- the endpoint they belong to and cascades on delete.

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

alter table credentials add column if not exists endpoint_id uuid references user_endpoints(id) on delete cascade;
create index if not exists credentials_endpoint_idx on credentials (endpoint_id) where endpoint_id is not null;

-- Placeholder catalog row so credentials.provider_id can keep its foreign key
-- for custom credentials. It stays disabled and is never used for routing.
insert into providers (id, name, protocol, base_url, tos_status, enabled)
values ('custom', 'Custom (OpenAI-compatible)', 'openai', 'https://custom.invalid', 'allowed', false)
on conflict (id) do nothing;
