-- 0005_pricing_billing (down): drop pricing/billing structures in reverse.

alter table usage_events drop column if exists output_price_micro;
alter table usage_events drop column if exists input_price_micro;
alter table usage_events drop column if exists discount_bps;
alter table usage_events drop column if exists cost_micro;
alter table usage_events drop column if exists model_id;

drop table if exists wallet_ledger;
drop table if exists wallet_holds;
drop table if exists user_wallets;
drop table if exists user_model_discounts;

drop index if exists models_group_idx;
alter table models drop column if exists discount_bps;
alter table models drop column if exists price_output_micro;
alter table models drop column if exists price_input_micro;
alter table models drop column if exists group_id;

drop table if exists model_groups;
