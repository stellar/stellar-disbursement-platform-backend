-- Muxed accounts (M..., SEP-23) have 69 characters.

-- +migrate Up

ALTER TABLE submitter_transactions ALTER COLUMN destination TYPE VARCHAR(69);

-- +migrate Down

-- Fails once a payment to a muxed account has been stored.
ALTER TABLE submitter_transactions ALTER COLUMN destination TYPE VARCHAR(56);
