drop table if exists twofa_recovery_codes;
drop table if exists twofa_challenges;
drop index if exists email_tokens_user_kind_idx;
drop table if exists email_tokens;
alter table users drop column if exists totp_enabled;
alter table users drop column if exists totp_secret;
alter table users drop column if exists email_verified_at;
