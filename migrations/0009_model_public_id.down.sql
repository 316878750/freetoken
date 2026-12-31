drop index if exists models_public_id_idx;
alter table models drop constraint if exists models_public_id_len;
alter table models drop column if exists public_id;
