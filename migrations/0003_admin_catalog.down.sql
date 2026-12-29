-- 0003_admin_catalog (down): remove catalog provenance columns.

alter table models drop column if exists admin_locked;
alter table models drop column if exists origin;
alter table providers drop column if exists admin_locked;
alter table providers drop column if exists origin;
