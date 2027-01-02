drop index if exists wallet_ledger_topup_order_key;
alter table payment_orders drop constraint if exists payment_orders_kind_plan_check;
alter table payment_orders drop column if exists kind;
alter table payment_orders drop constraint if exists payment_orders_plan_check;
alter table payment_orders add constraint payment_orders_plan_check
  check (plan in ('plus', 'pro', 'team'));
