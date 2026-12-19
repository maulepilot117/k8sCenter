-- Index for the change_receipts retention sweep. Migration 000040.
-- Re-runnable (IF NOT EXISTS).
--
-- The 30-day sweep deletes WHERE created_at < cutoff. The only index on
-- created_at alone is partial (WHERE completed_at IS NULL), so the sweep
-- scanned the whole table.
CREATE INDEX IF NOT EXISTS idx_change_receipts_created_at
    ON change_receipts (created_at);
