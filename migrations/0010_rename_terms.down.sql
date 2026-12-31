-- 0010_rename_terms (down): restore the original internal names.

-- 3) upstream API key pool
alter table upstream_api_key_quota_windows rename to platform_quota_windows;
alter table platform_quota_windows rename constraint upstream_api_key_quota_windows_pkey to platform_quota_windows_pkey;
alter table platform_quota_windows rename constraint upstream_api_key_quota_windows_upstream_api_key_id_fkey to platform_quota_windows_platform_key_id_fkey;
alter table platform_quota_windows rename column model_id to model_key;
alter table platform_quota_windows rename column upstream_api_key_id to platform_key_id;

alter table usage_events rename column upstream_api_key_id to platform_key_id;

alter index if exists upstream_api_keys_provider_idx rename to platform_keys_provider_idx;
alter table upstream_api_keys rename constraint upstream_api_keys_provider_id_key_fingerprint_key to platform_keys_provider_id_key_fingerprint_key;
alter table upstream_api_keys rename constraint upstream_api_keys_pkey to platform_keys_pkey;
alter table upstream_api_keys rename to platform_keys;

-- 2) upstream model name
alter table usage_events rename column model_id to model_key;

alter table models rename constraint models_provider_id_model_id_key to models_provider_id_model_key_key;
alter index if exists models_model_id_idx rename to models_model_key_idx;
alter table models rename column model_id to model_key;

-- 1) numeric surrogate keys
alter table usage_events rename column catalog_model_id to model_id;
alter table wallet_ledger rename column catalog_model_id to model_id;
alter table user_model_discounts rename constraint user_model_discounts_catalog_model_id_fkey to user_model_discounts_model_id_fkey;
alter table user_model_discounts rename column catalog_model_id to model_id;
