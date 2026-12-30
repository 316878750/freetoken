-- 0006_cache_pricing (down): drop cache pricing / accounting columns.

alter table usage_events drop column if exists cache_write_price_micro;
alter table usage_events drop column if exists cache_read_price_micro;
alter table usage_events drop column if exists cache_write_tokens;
alter table usage_events drop column if exists cache_read_tokens;

alter table models drop column if exists price_cache_write_micro;
alter table models drop column if exists price_cache_read_micro;
