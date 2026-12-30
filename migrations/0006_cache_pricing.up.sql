-- 0006_cache_pricing: separate cache read / cache write prices on models and
-- cache token accounting on the usage ledger.
--
-- Prices use the same unit as price_input_micro / price_output_micro:
-- micro-CNY per million tokens. A cache price of 0 means "no separate cache
-- price": cached tokens fall back to the input price (see store.Pricing).
--
-- Cache token semantics:
--   cache_read_tokens  — prompt tokens served from the provider's prompt cache
--                        (a subset of input_tokens: OpenAI cached_tokens,
--                        Gemini cachedContentTokenCount, Anthropic
--                        cache_read_input_tokens).
--   cache_write_tokens — prompt tokens written into the prompt cache
--                        (additional to input_tokens: Anthropic
--                        cache_creation_input_tokens).

alter table models add column if not exists price_cache_read_micro bigint not null default 0 check (price_cache_read_micro >= 0);
alter table models add column if not exists price_cache_write_micro bigint not null default 0 check (price_cache_write_micro >= 0);

alter table usage_events add column if not exists cache_read_tokens int not null default 0;
alter table usage_events add column if not exists cache_write_tokens int not null default 0;
alter table usage_events add column if not exists cache_read_price_micro bigint not null default 0;
alter table usage_events add column if not exists cache_write_price_micro bigint not null default 0;
