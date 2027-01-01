-- 0012_key_model_filter: bind a upstream API key to specific models.
--
-- Some upstream keys are scoped to a subset of models (for example a key that
-- only has quota for one model family). `model_filter` is a comma-separated
-- list of upstream model IDs; an entry ending in `*` is a prefix match
-- (e.g. `kimi-*`). Empty means the key may serve every model of its channel.
-- The gateway only pairs a model with keys whose filter matches it, so a
-- scoped key never produces a 404/403 attempt on an unrelated model.

alter table upstream_api_keys add column if not exists model_filter text not null default '';
alter table upstream_api_keys add constraint upstream_api_keys_model_filter_len check (char_length(model_filter) <= 500);
