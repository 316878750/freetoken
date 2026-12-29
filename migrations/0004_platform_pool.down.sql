-- 0004_platform_pool (down): drop platform pool tables and usage columns.

alter table usage_events drop column if exists route_source;
alter table usage_events drop column if exists platform_key_id;
drop table if exists user_platform_windows;
drop table if exists platform_quota_windows;
drop table if exists platform_keys;
