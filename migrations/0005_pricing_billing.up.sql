-- 0005_pricing_billing: model groups, per-model pricing with discount rates,
-- per-user special discounts, user wallets with hold/settle accounting and
-- billing columns on the usage ledger.
--
-- Money unit: micro-CNY (1e-6 yuan). Prices are stored per million tokens as
-- `price_input_micro` / `price_output_micro` (micro-CNY per 1M tokens).
-- Discounts are integer basis points: 10000 = 1.0000 (list price), 8000 = 0.80.

create table if not exists model_groups (
  id           bigint generated always as identity primary key,
  name         text not null unique,
  description  text not null default '',
  discount_bps int not null default 10000 check (discount_bps between 1 and 10000),
  sort_order   int not null default 0,
  enabled      boolean not null default true,
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);

alter table models add column if not exists group_id bigint references model_groups(id) on delete set null;
alter table models add column if not exists price_input_micro bigint not null default 0 check (price_input_micro >= 0);
alter table models add column if not exists price_output_micro bigint not null default 0 check (price_output_micro >= 0);
alter table models add column if not exists discount_bps int not null default 10000 check (discount_bps between 1 and 10000);
create index if not exists models_group_idx on models (group_id);

create table if not exists user_model_discounts (
  user_id      bigint not null references users(id) on delete cascade,
  model_id     bigint not null references models(id) on delete cascade,
  discount_bps int not null check (discount_bps between 1 and 10000),
  note         text not null default '',
  expires_at   timestamptz,
  created_by   bigint,
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now(),
  primary key (user_id, model_id)
);

create table if not exists user_wallets (
  user_id               bigint primary key references users(id) on delete cascade,
  balance_micro         bigint not null default 0,
  total_recharged_micro bigint not null default 0,
  total_spent_micro     bigint not null default 0,
  updated_at            timestamptz not null default now()
);

create table if not exists wallet_holds (
  request_id  uuid primary key,
  user_id     bigint not null references users(id) on delete cascade,
  amount_micro bigint not null check (amount_micro >= 0),
  created_at  timestamptz not null default now()
);
create index if not exists wallet_holds_created_idx on wallet_holds (created_at);

create table if not exists wallet_ledger (
  id                  bigint generated always as identity primary key,
  user_id             bigint not null references users(id) on delete cascade,
  kind                text not null check (kind in ('signup_bonus','recharge','adjust','consume','refund')),
  amount_micro        bigint not null,
  balance_after_micro bigint not null,
  model_id            bigint,
  request_id          uuid,
  note                text not null default '',
  created_by          bigint,
  created_at          timestamptz not null default now()
);
create index if not exists wallet_ledger_user_created_idx on wallet_ledger (user_id, created_at desc);

alter table usage_events add column if not exists model_id bigint;
alter table usage_events add column if not exists cost_micro bigint not null default 0;
alter table usage_events add column if not exists discount_bps int not null default 10000;
alter table usage_events add column if not exists input_price_micro bigint not null default 0;
alter table usage_events add column if not exists output_price_micro bigint not null default 0;
