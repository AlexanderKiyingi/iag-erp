-- Internal audit: engagements, programs, workpapers, findings, controls,
-- recommendations and follow-ups, and the trail of every change to them.
--
-- The Auditor app called /api/v1/audit/:module, which did not exist. Links
-- between registers are real references; the app still shows and accepts the
-- other record's reference or name.
CREATE TABLE IF NOT EXISTS erp_audit_engagements (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code        TEXT NOT NULL UNIQUE,
    name        TEXT NOT NULL,
    auditee     TEXT NOT NULL DEFAULT '',
    lead        TEXT NOT NULL DEFAULT '',
    period      TEXT NOT NULL DEFAULT '',
    start_date  DATE,
    end_date    DATE,
    risk        TEXT NOT NULL,
    objective   TEXT NOT NULL DEFAULT '',
    attachments TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'Planned',
    created_by  TEXT NOT NULL DEFAULT '',
    updated_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (end_date IS NULL OR start_date IS NULL OR end_date >= start_date)
);

CREATE TABLE IF NOT EXISTS erp_audit_controls (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code        TEXT NOT NULL UNIQUE,
    name        TEXT NOT NULL,
    process     TEXT NOT NULL,
    owner       TEXT NOT NULL DEFAULT '',
    frequency   TEXT NOT NULL,
    design      TEXT NOT NULL DEFAULT 'Not tested',
    operating   TEXT NOT NULL DEFAULT 'Not tested',
    description TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'Active',
    created_by  TEXT NOT NULL DEFAULT '',
    updated_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS erp_audit_programs (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code          TEXT NOT NULL UNIQUE,
    name          TEXT NOT NULL,
    engagement_id UUID NOT NULL REFERENCES erp_audit_engagements(id),
    control_id    UUID REFERENCES erp_audit_controls(id),
    objective     TEXT NOT NULL DEFAULT '',
    procedure     TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'Not started',
    created_by    TEXT NOT NULL DEFAULT '',
    updated_by    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS erp_audit_workpapers (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code          TEXT NOT NULL UNIQUE,
    name          TEXT NOT NULL,
    engagement_id UUID NOT NULL REFERENCES erp_audit_engagements(id),
    preparer      TEXT NOT NULL DEFAULT '',
    reviewer      TEXT NOT NULL DEFAULT '',
    work_date     DATE,
    notes         TEXT NOT NULL DEFAULT '',
    attachments   TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'Draft',
    created_by    TEXT NOT NULL DEFAULT '',
    updated_by    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (lower(btrim(reviewer)) <> lower(btrim(preparer)) OR btrim(reviewer) = '')
);

CREATE TABLE IF NOT EXISTS erp_audit_findings (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code           TEXT NOT NULL UNIQUE,
    name           TEXT NOT NULL,
    engagement_id  UUID NOT NULL REFERENCES erp_audit_engagements(id),
    severity       TEXT NOT NULL,
    owner          TEXT NOT NULL DEFAULT '',
    due_date       DATE,
    criteria       TEXT NOT NULL DEFAULT '',
    condition      TEXT NOT NULL,
    cause          TEXT NOT NULL DEFAULT '',
    effect         TEXT NOT NULL DEFAULT '',
    recommendation TEXT NOT NULL DEFAULT '',
    attachments    TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'Open',
    created_by     TEXT NOT NULL DEFAULT '',
    updated_by     TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Overdue is never stored: it is read from due_date and a status still open.
CREATE TABLE IF NOT EXISTS erp_audit_recommendations (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code        TEXT NOT NULL UNIQUE,
    name        TEXT NOT NULL,
    finding_id  UUID NOT NULL REFERENCES erp_audit_findings(id),
    owner       TEXT NOT NULL,
    due_date    DATE,
    priority    TEXT NOT NULL,
    action      TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'Open' CHECK (status <> 'Overdue'),
    created_by  TEXT NOT NULL DEFAULT '',
    updated_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS erp_audit_follow_ups (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code              TEXT NOT NULL UNIQUE,
    name              TEXT NOT NULL,
    recommendation_id UUID NOT NULL REFERENCES erp_audit_recommendations(id),
    auditor           TEXT NOT NULL DEFAULT '',
    follow_date       DATE,
    result            TEXT NOT NULL DEFAULT 'Open',
    notes             TEXT NOT NULL DEFAULT '',
    attachments       TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'Scheduled',
    created_by        TEXT NOT NULL DEFAULT '',
    updated_by        TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS erp_audit_programs_engagement ON erp_audit_programs (engagement_id);
CREATE INDEX IF NOT EXISTS erp_audit_workpapers_engagement ON erp_audit_workpapers (engagement_id);
CREATE INDEX IF NOT EXISTS erp_audit_findings_engagement ON erp_audit_findings (engagement_id);
CREATE INDEX IF NOT EXISTS erp_audit_recommendations_finding ON erp_audit_recommendations (finding_id);
CREATE INDEX IF NOT EXISTS erp_audit_follow_ups_recommendation ON erp_audit_follow_ups (recommendation_id);

-- The trail: one row per change, kept by the service, never edited or removed.
CREATE TABLE IF NOT EXISTS erp_audit_trail (
    id           BIGSERIAL PRIMARY KEY,
    logged_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    module       TEXT NOT NULL,
    record_id    UUID NOT NULL,
    record_code  TEXT NOT NULL,
    record_name  TEXT NOT NULL DEFAULT '',
    action       TEXT NOT NULL,
    user_name    TEXT NOT NULL DEFAULT '',
    user_email   TEXT NOT NULL DEFAULT '',
    changes      JSONB NOT NULL DEFAULT '{}'::jsonb,
    reason       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS erp_audit_trail_record ON erp_audit_trail (module, record_id, id);

CREATE OR REPLACE FUNCTION erp_audit_trail_keep() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'the audit trail is append-only';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS erp_audit_trail_no_change ON erp_audit_trail;
CREATE TRIGGER erp_audit_trail_no_change
    BEFORE UPDATE OR DELETE ON erp_audit_trail
    FOR EACH ROW EXECUTE FUNCTION erp_audit_trail_keep();
