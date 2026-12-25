-- Clock-in checked here, a change trail written here, and staff documents
-- (decisions 2026-12-24).
--
-- 1. Punch attempts. The IAG HR app checked a punch's location against the
--    sites, blocks and route corridors in the browser and wrote refused
--    attempts back as a whole-list save that only HR could make. The clock
--    routes here accepted any punch and dropped the location. Now every punch
--    that reaches this service, kept or refused, is one row here, with the
--    service's own verdict on where it was made. Rows are never edited.
--
-- 2. Change trail. The app's audit trail was written by each browser, so a
--    save that failed, or one made by a member of staff who could not write
--    the trail, left no row. Every change made through this service is now
--    recorded here, by the service, after it succeeds. Rows are never edited.
--
-- 3. Documents for all staff. HR can publish a file to everybody (the staff
--    handbook, a policy); each member of staff then sees it among their own
--    documents.

CREATE TABLE IF NOT EXISTS erp_punch_attempts (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_no      TEXT NOT NULL,
    kind             TEXT NOT NULL CHECK (kind IN ('in', 'out')),
    accepted         BOOLEAN NOT NULL,
    -- Verified: inside a fence. Flagged: just outside. Outside: further out or
    -- no fence set up. Unchecked: no location was sent.
    verification     TEXT NOT NULL CHECK (verification IN ('Verified', 'Flagged', 'Outside', 'Unchecked')),
    -- Where the decision came from: this service, or the device before it sent
    -- anything (a failed fingerprint, for instance).
    decided_by       TEXT NOT NULL DEFAULT 'service' CHECK (decided_by IN ('service', 'device')),
    reason           TEXT NOT NULL DEFAULT '',
    zone_name        TEXT NOT NULL DEFAULT '',
    zone_kind        TEXT NOT NULL DEFAULT '',
    distance_m       INTEGER,
    latitude         NUMERIC(9, 6),
    longitude        NUMERIC(9, 6),
    accuracy_m       NUMERIC(8, 1),
    wifi_bssid       TEXT NOT NULL DEFAULT '',
    override_reason  TEXT NOT NULL DEFAULT '',
    overridden_by    TEXT NOT NULL DEFAULT '',
    terminal_id      TEXT NOT NULL DEFAULT '',
    recorded_by      TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS erp_punch_attempts_created_idx ON erp_punch_attempts (created_at DESC);
CREATE INDEX IF NOT EXISTS erp_punch_attempts_employee_idx ON erp_punch_attempts (employee_no, created_at DESC);

CREATE TABLE IF NOT EXISTS erp_change_trail (
    id           BIGSERIAL PRIMARY KEY,
    logged_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    user_name    TEXT NOT NULL DEFAULT '',
    user_email   TEXT NOT NULL DEFAULT '',
    employee_no  TEXT NOT NULL DEFAULT '',
    action       TEXT NOT NULL,
    area         TEXT NOT NULL DEFAULT '',
    record_label TEXT NOT NULL DEFAULT '',
    method       TEXT NOT NULL,
    route        TEXT NOT NULL,
    status_code  INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS erp_change_trail_logged_idx ON erp_change_trail (logged_at DESC);

-- Rows in both tables are evidence: refuse an UPDATE or DELETE outright, even
-- from this service's own login, rather than trusting every code path.
CREATE OR REPLACE FUNCTION erp_refuse_rewrite() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS erp_punch_attempts_append_only ON erp_punch_attempts;
CREATE TRIGGER erp_punch_attempts_append_only
    BEFORE UPDATE OR DELETE ON erp_punch_attempts
    FOR EACH ROW EXECUTE FUNCTION erp_refuse_rewrite();

DROP TRIGGER IF EXISTS erp_change_trail_append_only ON erp_change_trail;
CREATE TRIGGER erp_change_trail_append_only
    BEFORE UPDATE OR DELETE ON erp_change_trail
    FOR EACH ROW EXECUTE FUNCTION erp_refuse_rewrite();

ALTER TABLE erp_attachments
    ADD COLUMN IF NOT EXISTS published_to_staff BOOLEAN NOT NULL DEFAULT false;
