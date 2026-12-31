-- 0011_drop_provider_tos: drop the provider ToS/Docs metadata.
--
-- The platform does not resell models on users' behalf, so the ToS status gate
-- (allowed / caution / forbidden) and the optional Docs / ToS reference URLs
-- are no longer meaningful. The console no longer shows or edits them.

alter table providers drop column if exists tos_status;
alter table providers drop column if exists docs_url;
alter table providers drop column if exists tos_url;
