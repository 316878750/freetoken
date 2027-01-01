-- 0015_p1_p2: ERC20 payment methods, persistent HTTP request logs, invoices
-- and the upstream key health-check history.

-- P2-1: ERC20 (Ethereum) stablecoin orders share payment_orders with the
-- TRC20 ones; only the provider check constraint needs to be widened.
alter table payment_orders drop constraint if exists payment_orders_provider_check;
alter table payment_orders add constraint payment_orders_provider_check
  check (provider in ('wechat', 'usdt', 'usdc', 'usdt_erc20', 'usdc_erc20'));

-- P1-4: persistent HTTP request log (both public and console planes).
create table if not exists request_logs (
  id          bigint generated always as identity primary key,
  request_id  text not null default '',
  plane       text not null,
  method      text not null,
  path        text not null,
  route       text not null default '',
  status      int not null,
  duration_ms double precision not null default 0,
  bytes       bigint not null default 0,
  ip          text not null default '',
  user_agent  text not null default '',
  user_id     bigint,
  provider_id text not null default '',
  model_id    text not null default '',
  error_code  text not null default '',
  created_at  timestamptz not null default now()
);
create index if not exists request_logs_created_idx on request_logs (created_at desc, id desc);
create index if not exists request_logs_plane_created_idx on request_logs (plane, created_at desc);
create index if not exists request_logs_status_idx on request_logs (status, created_at desc);
create index if not exists request_logs_user_idx on request_logs (user_id, created_at desc);
create index if not exists request_logs_route_idx on request_logs (route, created_at desc);

-- P1-2: invoices issued for paid orders.
create table if not exists invoices (
  id           uuid primary key,
  number       text not null unique,
  user_id      bigint not null references users(id) on delete cascade,
  order_id     uuid not null references payment_orders(id) on delete cascade,
  status       text not null default 'issued' check (status in ('issued', 'void')),
  title        text not null default '',
  tax_id       text not null default '',
  email        text not null default '',
  amount_micro bigint not null check (amount_micro >= 0),
  currency     text not null default 'USD',
  created_at   timestamptz not null default now(),
  voided_at    timestamptz
);
create unique index if not exists invoices_order_key on invoices (order_id);
create index if not exists invoices_user_idx on invoices (user_id, created_at desc);

-- P1-1: history of scheduled/manual upstream key health checks.
create table if not exists upstream_key_checks (
  id          bigint generated always as identity primary key,
  key_id      uuid not null,
  provider_id text not null,
  status      text not null,
  detail      text not null default '',
  latency_ms  int not null default 0,
  checked_at  timestamptz not null default now()
);
create index if not exists upstream_key_checks_key_idx on upstream_key_checks (key_id, checked_at desc);
create index if not exists upstream_key_checks_time_idx on upstream_key_checks (checked_at desc);
