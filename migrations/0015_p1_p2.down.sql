drop table if exists upstream_key_checks;
drop table if exists invoices;
drop table if exists request_logs;
alter table payment_orders drop constraint if exists payment_orders_provider_check;
update payment_orders set provider = 'usdt' where provider = 'usdt_erc20';
update payment_orders set provider = 'usdc' where provider = 'usdc_erc20';
alter table payment_orders add constraint payment_orders_provider_check
  check (provider in ('wechat', 'usdt', 'usdc'));
