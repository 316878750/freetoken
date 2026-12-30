-- 0008_drop_byok: remove the legacy BYOK / custom-endpoint architecture.
--
-- The platform is now the sole supplier of upstream models: administrators
-- onboard channels (providers) and their platform keys, and every caller uses
-- a platform API token (ft_...). User-owned provider credentials, per-user
-- DEKs, custom endpoints and per-credential quota windows no longer exist.
--
-- route_source collapses to a single value ("platform"), so the column and
-- the platform_servable eligibility flag are removed as well: every enabled
-- model of a channel with usable platform keys is platform-served.

drop table if exists quota_windows;
drop table if exists credentials;
drop table if exists user_endpoints;
drop table if exists user_deks;

alter table usage_events drop column if exists credential_id;
alter table usage_events drop column if exists route_source;

alter table models drop column if exists platform_servable;

-- Placeholder catalog row that existed only so credentials.provider_id could
-- keep its foreign key for custom endpoints.
delete from providers where id = 'custom';
