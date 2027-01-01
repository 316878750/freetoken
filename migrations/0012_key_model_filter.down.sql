-- 0012_key_model_filter (down): drop the key-to-model affinity column.

alter table upstream_api_keys drop constraint if exists upstream_api_keys_model_filter_len;
alter table upstream_api_keys drop column if exists model_filter;
