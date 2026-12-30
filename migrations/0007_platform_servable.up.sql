-- 0007_platform_servable: decouple platform-pool eligibility from is_free.
--
-- platform_servable controls whether a model can be routed through the
-- platform key pool and billed against the user's wallet (or served free when
-- all four prices are zero). is_free stays as a display / pricing hint for the
-- model square and for upstream-free-tier models.
--
-- Default true keeps every existing model platform-servable, preserving the
-- previous behaviour (where is_free implied platform pool eligibility).
alter table models add column if not exists platform_servable boolean not null default true;
