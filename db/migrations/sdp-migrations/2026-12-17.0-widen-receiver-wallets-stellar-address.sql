-- Muxed accounts (M..., SEP-23) have 69 characters. The audit table mirrors the column, so it must be widened as well:
-- its trigger inserts the same value.

-- +migrate Up

ALTER TABLE receiver_wallets ALTER COLUMN stellar_address TYPE VARCHAR(69);
ALTER TABLE receiver_wallets_audit ALTER COLUMN stellar_address TYPE VARCHAR(69);

-- +migrate Down

-- Fails once a muxed account has been stored.
ALTER TABLE receiver_wallets_audit ALTER COLUMN stellar_address TYPE VARCHAR(56);
ALTER TABLE receiver_wallets ALTER COLUMN stellar_address TYPE VARCHAR(56);
