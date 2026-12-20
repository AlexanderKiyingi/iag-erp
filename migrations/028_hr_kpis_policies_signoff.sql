-- KPIs, policy sign-off, candidate ratings, reminders and three-party reviews.
--
-- Additive: new tables, and two columns on erp_applications. Apply it BEFORE
-- the binary that reads them. That binary selects the new columns, so the
-- other order breaks the applications list until this runs.

-- ---------------------------------------------------------------------------
-- Applications: a rating, and where this application came from
-- ---------------------------------------------------------------------------

-- Nullable: not rated yet is not the same answer as one star.
ALTER TABLE erp_applications
    ADD COLUMN IF NOT EXISTS rating SMALLINT CHECK (rating BETWEEN 1 AND 5);

-- The source sat on the candidate, who is matched by email, so a second
-- application kept the first one's source. It belongs to the application.
ALTER TABLE erp_applications
    ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT '';

UPDATE erp_applications ap SET source = c.source
FROM erp_candidates c
WHERE c.id = ap.candidate_id AND ap.source = '' AND c.source <> '';

-- ---------------------------------------------------------------------------
-- KPIs: a target per person, and one reading a month
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_employee_kpis (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    name        TEXT NOT NULL CHECK (name <> ''),
    unit        TEXT NOT NULL DEFAULT '',
    -- Defects and days-to-close are met at or under target.
    direction   TEXT NOT NULL DEFAULT 'higher' CHECK (direction IN ('higher', 'lower')),
    target      NUMERIC(20, 4) NOT NULL CHECK (target >= 0),
    weight      NUMERIC(7, 2) NOT NULL DEFAULT 1 CHECK (weight > 0),
    -- Retired rather than deleted: its readings are somebody's record.
    active      BOOLEAN NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (direction = 'lower' OR target > 0)
);

CREATE INDEX IF NOT EXISTS erp_employee_kpis_employee_idx
    ON erp_employee_kpis (employee_id, active);

CREATE TABLE IF NOT EXISTS erp_kpi_readings (
    kpi_id      UUID NOT NULL REFERENCES erp_employee_kpis (id) ON DELETE CASCADE,
    period      DATE NOT NULL CHECK (EXTRACT(DAY FROM period) = 1),
    value       NUMERIC(20, 4) NOT NULL CHECK (value >= 0),
    note        TEXT NOT NULL DEFAULT '',
    recorded_by_employee_no TEXT NOT NULL DEFAULT '',
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (kpi_id, period)
);

-- ---------------------------------------------------------------------------
-- Policies: what staff are asked to read and sign
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_policies (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name       TEXT NOT NULL CHECK (name <> ''),
    revision   INT NOT NULL DEFAULT 1,
    active     BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS erp_policies_active_name_idx
    ON erp_policies (lower(name)) WHERE active;

-- The text lives here, one row per revision, so a signature always points at
-- the words that were signed and not at whatever the policy says today.
CREATE TABLE IF NOT EXISTS erp_policy_revisions (
    policy_id    UUID NOT NULL REFERENCES erp_policies (id) ON DELETE CASCADE,
    revision     INT NOT NULL,
    version      TEXT NOT NULL DEFAULT '1.0',
    body         TEXT NOT NULL DEFAULT '',
    document_url TEXT NOT NULL DEFAULT '',
    published_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (policy_id, revision),
    CHECK (body <> '' OR document_url <> '')
);

CREATE TABLE IF NOT EXISTS erp_policy_signatures (
    policy_id   UUID NOT NULL,
    revision    INT NOT NULL,
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    signed_name TEXT NOT NULL,
    signed_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (policy_id, revision, employee_id),
    FOREIGN KEY (policy_id, revision) REFERENCES erp_policy_revisions (policy_id, revision) ON DELETE CASCADE
);

-- ---------------------------------------------------------------------------
-- Review sign-off: manager, employee, HR
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_review_signatures (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    review_id   UUID NOT NULL REFERENCES erp_performance_reviews (id) ON DELETE CASCADE,
    party       TEXT NOT NULL CHECK (party IN ('manager', 'employee', 'hr')),
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    signed_name TEXT NOT NULL,
    comment     TEXT NOT NULL DEFAULT '',
    signed_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Set when the review goes back to the manager. What was signed is about to
    -- change, so the signature stops counting, and stays on record.
    voided_at   TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS erp_review_signatures_live_idx
    ON erp_review_signatures (review_id, party) WHERE voided_at IS NULL;

-- A review acknowledged before this existed was signed by the employee.
INSERT INTO erp_review_signatures (review_id, party, employee_id, signed_name, signed_at)
SELECT r.id, 'employee', r.employee_id, TRIM(e.first_name || ' ' || e.last_name),
       COALESCE(r.acknowledged_at, r.updated_at)
FROM erp_performance_reviews r
JOIN erp_employees e ON e.id = r.employee_id
WHERE r.status = 'acknowledged'
  AND NOT EXISTS (SELECT 1 FROM erp_review_signatures s
                  WHERE s.review_id = r.id AND s.party = 'employee' AND s.voided_at IS NULL);

-- ---------------------------------------------------------------------------
-- Reminders: at most one a day to a person about one thing
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_reminder_log (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind        TEXT NOT NULL CHECK (kind IN ('review', 'policy', 'documents')),
    subject_id  UUID NOT NULL,
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    sent_on     DATE NOT NULL DEFAULT CURRENT_DATE,
    sent_by_employee_no TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (kind, subject_id, employee_id, sent_on)
);
