-- 0014_accounts: email verification, password reset tokens, TOTP 2FA.

alter table users add column if not exists email_verified_at timestamptz;
alter table users add column if not exists totp_secret text not null default '';
alter table users add column if not exists totp_enabled boolean not null default false;

create table if not exists email_tokens (
  id          bigint generated always as identity primary key,
  user_id     bigint not null references users(id) on delete cascade,
  kind        text not null check (kind in ('verify_email', 'reset_password')),
  token_hash  bytea not null unique,
  expires_at  timestamptz not null,
  used_at     timestamptz,
  created_at  timestamptz not null default now()
);
create index if not exists email_tokens_user_kind_idx on email_tokens (user_id, kind, created_at desc);

-- Short-lived login challenges issued after a correct password when the
-- account has TOTP enabled.
create table if not exists twofa_challenges (
  token_hash  bytea primary key,
  user_id     bigint not null references users(id) on delete cascade,
  expires_at  timestamptz not null,
  attempts    int not null default 0,
  created_at  timestamptz not null default now()
);

create table if not exists twofa_recovery_codes (
  user_id     bigint not null references users(id) on delete cascade,
  code_hash   bytea not null,
  used_at     timestamptz,
  created_at  timestamptz not null default now(),
  primary key (user_id, code_hash)
);
