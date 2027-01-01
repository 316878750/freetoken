-- 0013_payments: self-service plan orders paid through WeChat Pay Native QR
-- or TRC20 USDT/USDC transfers. payment_events (0001) records settled events
-- for idempotency.

alter table users add column if not exists plan_expires_at timestamptz;

create table if not exists payment_orders (
  id                uuid primary key,
  user_id           bigint not null references users(id) on delete cascade,
  plan              text not null check (plan in ('plus', 'pro', 'team')),
  provider          text not null check (provider in ('wechat', 'usdt', 'usdc')),
  amount_micro      bigint not null check (amount_micro > 0),
  currency          text not null default 'CNY',
  crypto_amount     text not null default '',
  status            text not null default 'pending' check (status in ('pending', 'paid', 'expired', 'cancelled', 'failed')),
  out_trade_no      text not null unique,
  provider_trade_no text not null default '',
  code_url          text not null default '',
  pay_address       text not null default '',
  tx_hash           text not null default '',
  paid_at           timestamptz,
  expires_at        timestamptz not null,
  created_at        timestamptz not null default now(),
  updated_at        timestamptz not null default now()
);
create index if not exists payment_orders_user_idx on payment_orders (user_id, created_at desc);
create index if not exists payment_orders_status_idx on payment_orders (status, created_at desc);
create unique index if not exists payment_orders_tx_hash_key on payment_orders (tx_hash) where tx_hash <> '';
