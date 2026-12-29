-- 0003_admin_catalog: distinguish seeded catalog rows from rows created or
-- edited by an administrator. The boot seed must not overwrite admin edits.

alter table providers add column if not exists origin text not null default 'seed' check (origin in ('seed', 'admin'));
alter table providers add column if not exists admin_locked boolean not null default false;

alter table models add column if not exists origin text not null default 'seed' check (origin in ('seed', 'admin'));
alter table models add column if not exists admin_locked boolean not null default false;
