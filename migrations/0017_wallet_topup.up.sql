-- Wallet balance top-up orders share payment_orders with plan subscriptions.
-- kind='wallet' orders carry plan='wallet' and credit the prepaid wallet on
-- settlement (via MarkPaymentOrderPaid) instead of changing the plan.

alter table payment_orders drop constraint if exists payment_orders_plan_check;
alter table payment_orders add column if not exists kind text not null default 'plan';
alter table payment_orders drop constraint if exists payment_orders_kind_plan_check;
alter table payment_orders add constraint payment_orders_kind_plan_check
  check ((kind = 'wallet' and plan = 'wallet') or (kind = 'plan' and plan in ('plus', 'pro', 'team')));

-- Defence-in-depth against double-crediting one order into wallet_ledger.
create unique index if not exists wallet_ledger_topup_order_key
  on wallet_ledger (request_id) where kind = 'recharge' and request_id is not null;
