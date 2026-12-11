-- 310_upstream_balance_auto_suspend.sql
-- Fourth batch for the upstream monitor: bookkeeping for the automatic
-- "balance reached zero -> stop scheduling" rule.
--
-- Purely additive. No existing column is changed or dropped, no foreign key is
-- added, and a database that never enables the rule behaves exactly as before
-- (both columns stay NULL for every row).
--
-- The two columns answer one question: "did THIS feature stop this account?"
-- Only rows carrying auto_suspended_reason = 'balance_zero' are ever restored
-- automatically. An account an operator switched off by hand has no marker and
-- is therefore never switched back on.

ALTER TABLE upstream_monitor_state
    ADD COLUMN IF NOT EXISTS auto_suspended_reason TEXT;

ALTER TABLE upstream_monitor_state
    ADD COLUMN IF NOT EXISTS auto_suspended_at TIMESTAMPTZ;

-- The balance value the decision was made on, so an operator can see what the
-- probe actually read at that moment instead of only "it was suspended".
ALTER TABLE upstream_monitor_state
    ADD COLUMN IF NOT EXISTS auto_suspended_balance NUMERIC(20, 8);
