-- App settings and form drafts for the HR app.
--
-- Both lived on the legacy Go API, which refuses a platform session, so every
-- change made on the HR app's Settings page and every saved draft was lost.
-- They now live here, beside the HR records.

-- One row per setting the HR app keeps (currencies, divisions, payslip items,
-- company details, ...). The service accepts only the names it knows.
CREATE TABLE IF NOT EXISTS erp_app_settings (
    name        TEXT PRIMARY KEY,
    value       JSONB NOT NULL,
    revision    BIGINT NOT NULL DEFAULT 1,
    updated_by  TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A form saved part-way by one person; only they see it.
CREATE TABLE IF NOT EXISTS erp_form_drafts (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner             TEXT NOT NULL,
    module            TEXT NOT NULL,
    entity            TEXT NOT NULL,
    source_record_id  TEXT NOT NULL DEFAULT '',
    title             TEXT NOT NULL DEFAULT '',
    data              JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS erp_form_drafts_owner_idx ON erp_form_drafts (owner, module, entity, updated_at DESC);
