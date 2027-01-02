-- 0016_security_hardening: billing idempotency, crypto amount uniqueness and
-- session-bound TOTP 2FA.

-- One consume ledger entry per request prevents double charging.
create unique index if not exists wallet_ledger_consume_request_key
  on wallet_ledger (request_id) where kind = 'consume' and request_id is not null;

-- Expire older duplicate pending crypto orders before enforcing uniqueness so
-- upgrades on live databases never fail on the index build.
update payment_orders p
   set status = 'expired', updated_at = now()
 where p.status = 'pending' and p.crypto_amount <> ''
   and exists (
     select 1 from payment_orders q
      where q.provider = p.provider
        and q.pay_address = p.pay_address
        and q.crypto_amount = p.crypto_amount
        and q.status = 'pending'
        and (q.created_at > p.created_at or (q.created_at = p.created_at and q.id > p.id))
   );

-- At most one pending crypto order per exact amount per receiving address.
create unique index if not exists payment_orders_pending_crypto_amount_key
  on payment_orders (provider, pay_address, crypto_amount)
  where status = 'pending' and crypto_amount <> '';

-- Track whether a session completed 2FA, and the last accepted TOTP step.
alter table sessions add column if not exists totp_verified boolean not null default false;
alter table users add column if not exists last_totp_step bigint not null default 0;
