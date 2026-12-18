-- firefly_tx_ref = the transaction group in Firefly III the rent was
-- booked as ("" = not booked there).
ALTER TABLE payments ADD COLUMN firefly_tx_ref TEXT NOT NULL DEFAULT '';