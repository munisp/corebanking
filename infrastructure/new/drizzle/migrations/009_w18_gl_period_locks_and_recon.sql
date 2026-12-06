-- W18-F3: GL audit gaps #3/#4/#5
-- A) recon_runs + reconciliation_alerts (tb-gl-reconciliation-go scheduler)
-- B) eod_settlements (eod-processor-go settlement executor)
-- C) gl_period_locks + journal_postings.posting_date (period close enforcement)

CREATE TABLE IF NOT EXISTS recon_runs (
    run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id TEXT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at TIMESTAMPTZ,
    drift_detected BOOLEAN NOT NULL DEFAULT FALSE,
    details JSONB NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_recon_runs_tenant ON recon_runs(tenant_id, started_at DESC);

CREATE TABLE IF NOT EXISTS reconciliation_alerts (
    alert_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id TEXT NOT NULL,
    run_id UUID NOT NULL,
    alert_type TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'INFO',
    message TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_recon_alerts_tenant ON reconciliation_alerts(tenant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS eod_settlements (
    id SERIAL PRIMARY KEY,
    run_id INT NOT NULL REFERENCES eod_runs(id),
    batch_id TEXT NOT NULL,
    batch_type TEXT NOT NULL,
    total_kobo BIGINT NOT NULL DEFAULT 0,
    journal_reference TEXT NOT NULL,
    settled_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (run_id, batch_id)
);

CREATE TABLE IF NOT EXISTS gl_period_locks (
    tenant_id TEXT NOT NULL,
    period TEXT NOT NULL,
    locked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    locked_by TEXT NOT NULL,
    UNIQUE (tenant_id, period)
);

ALTER TABLE journal_postings ADD COLUMN IF NOT EXISTS posting_date DATE;
