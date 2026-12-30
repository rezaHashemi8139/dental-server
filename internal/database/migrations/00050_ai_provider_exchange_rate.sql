-- AI gateway: the exchange rate also comes from the provider's account, whenever its balance is read.

-- +goose Up

-- NULL: the provider named in created_by_name stated the rate.
ALTER TABLE ai_exchange_rates ALTER COLUMN created_by DROP NOT NULL;

-- +goose Down

-- Calls refer to these rates, so they stay, with an id that belongs to nobody.
ALTER TABLE ai_exchange_rates DISABLE TRIGGER ai_exchange_rates_append_only;
UPDATE ai_exchange_rates SET created_by = '00000000-0000-0000-0000-000000000000' WHERE created_by IS NULL;
ALTER TABLE ai_exchange_rates ENABLE TRIGGER ai_exchange_rates_append_only;
ALTER TABLE ai_exchange_rates ALTER COLUMN created_by SET NOT NULL;
