-- IFRS9 ECL provision outbox: durable posting to journal-posting-go.
-- Written in the SAME transaction as the ECL computation result.
CREATE TABLE IF NOT EXISTS ifrs9_provision_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id VARCHAR(64) NOT NULL,
    period VARCHAR(32),
    stage1_amount_kobo BIGINT NOT NULL DEFAULT 0,
    stage2_amount_kobo BIGINT NOT NULL DEFAULT 0,
    stage3_amount_kobo BIGINT NOT NULL DEFAULT 0,
    payload JSONB NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'posted', 'failed')),
    attempts INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    posted_at TIMESTAMPTZ,
    gl_journal_id VARCHAR(96)
);

CREATE INDEX IF NOT EXISTS idx_ifrs9_outbox_status_created
    ON ifrs9_provision_outbox (status, created_at);

CREATE INDEX IF NOT EXISTS idx_ifrs9_outbox_tenant_period
    ON ifrs9_provision_outbox (tenant_id, period);
