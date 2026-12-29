-- 0002_custom_endpoints (down): drop custom endpoints and their link column.

alter table credentials drop column if exists endpoint_id;
drop table if exists user_endpoints;
delete from providers where id = 'custom';
