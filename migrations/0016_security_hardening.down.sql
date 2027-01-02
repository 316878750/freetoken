alter table users drop column if exists last_totp_step;
alter table sessions drop column if exists totp_verified;
drop index if exists payment_orders_pending_crypto_amount_key;
drop index if exists wallet_ledger_consume_request_key;
