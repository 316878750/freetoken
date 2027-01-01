drop index if exists payment_orders_tx_hash_key;
drop index if exists payment_orders_status_idx;
drop index if exists payment_orders_user_idx;
drop table if exists payment_orders;
alter table users drop column if exists plan_expires_at;
