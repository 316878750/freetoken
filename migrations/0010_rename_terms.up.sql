-- 0010_rename_terms: align internal schema names with the console vocabulary.
--
-- The name "model_id" was already taken by the numeric surrogate key that
-- references models(id); it is renamed to catalog_model_id first so that
-- model_key (the upstream model name, what the console calls Model ID) can
-- take the model_id name.
--
--   user_model_discounts.model_id / wallet_ledger.model_id /
--   usage_events.model_id           -> catalog_model_id
--   *.model_key                     -> model_id
--   platform_keys                   -> upstream_api_keys
--   platform_key_id                 -> upstream_api_key_id
--   platform_quota_windows          -> upstream_api_key_quota_windows

-- 1) numeric surrogate keys -> catalog_model_id ------------------------------
alter table user_model_discounts rename column model_id to catalog_model_id;
alter table user_model_discounts rename constraint user_model_discounts_model_id_fkey to user_model_discounts_catalog_model_id_fkey;
alter table wallet_ledger rename column model_id to catalog_model_id;
alter table usage_events rename column model_id to catalog_model_id;

-- 2) upstream model name -> model_id -----------------------------------------
alter table models rename column model_key to model_id;
alter index if exists models_model_key_idx rename to models_model_id_idx;
alter table models rename constraint models_provider_id_model_key_key to models_provider_id_model_id_key;

alter table usage_events rename column model_key to model_id;

-- 3) upstream API key pool ---------------------------------------------------
alter table platform_keys rename to upstream_api_keys;
alter table upstream_api_keys rename constraint platform_keys_pkey to upstream_api_keys_pkey;
alter table upstream_api_keys rename constraint platform_keys_provider_id_key_fingerprint_key to upstream_api_keys_provider_id_key_fingerprint_key;
alter index if exists platform_keys_provider_idx rename to upstream_api_keys_provider_idx;

alter table usage_events rename column platform_key_id to upstream_api_key_id;

alter table platform_quota_windows rename column platform_key_id to upstream_api_key_id;
alter table platform_quota_windows rename column model_key to model_id;
alter table platform_quota_windows rename constraint platform_quota_windows_platform_key_id_fkey to upstream_api_key_quota_windows_upstream_api_key_id_fkey;
alter table platform_quota_windows rename to upstream_api_key_quota_windows;
alter table upstream_api_key_quota_windows rename constraint platform_quota_windows_pkey to upstream_api_key_quota_windows_pkey;
