-- 0009_model_public_id: caller-facing model ids (aliases).
--
-- `models.public_id` is the model name callers use. When set, GET /v1/models
-- exposes the alias instead of `provider/model_key`, and a request naming the
-- alias is routed to every enabled model sharing it (ordered by priority,
-- then provider, then model_key) so one public name can fall back across
-- channels. Empty means "no alias": the model stays addressed as
-- `provider/model_key`. The upstream `model_key` sent to providers never
-- changes.

alter table models add column if not exists public_id text not null default '';
alter table models add constraint models_public_id_len check (char_length(public_id) <= 128);
create index if not exists models_public_id_idx on models (public_id) where public_id <> '';
