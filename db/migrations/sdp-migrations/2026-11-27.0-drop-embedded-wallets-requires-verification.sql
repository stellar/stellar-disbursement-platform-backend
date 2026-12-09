-- +migrate Up

ALTER TABLE embedded_wallets DROP COLUMN requires_verification;

-- +migrate Down

ALTER TABLE embedded_wallets ADD COLUMN requires_verification BOOLEAN NOT NULL DEFAULT FALSE;

-- Refill from pending disbursements that require verification, so older code doesn't auto-register those receivers.
UPDATE embedded_wallets ew
SET requires_verification = TRUE
WHERE EXISTS (
    SELECT 1
    FROM payments p
        JOIN disbursements d ON d.id = p.disbursement_id
    WHERE p.receiver_wallet_id = ew.receiver_wallet_id
        AND p.status IN ('DRAFT', 'READY', 'PAUSED')
        AND d.verification_field IS NOT NULL
);
