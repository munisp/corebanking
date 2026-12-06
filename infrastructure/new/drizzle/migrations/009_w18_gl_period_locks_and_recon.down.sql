-- W18-F3 down migration
DROP TABLE IF EXISTS eod_settlements;
DROP TABLE IF EXISTS reconciliation_alerts;
DROP TABLE IF EXISTS recon_runs;
DROP TABLE IF EXISTS gl_period_locks;
ALTER TABLE journal_postings DROP COLUMN IF EXISTS posting_date;
