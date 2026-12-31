-- 0011_drop_provider_tos (down): restore the provider ToS/Docs columns.

alter table providers add column if not exists docs_url text;
alter table providers add column if not exists tos_url text;
alter table providers add column if not exists tos_status text not null default 'caution'
  check (tos_status in ('allowed', 'caution', 'forbidden'));
