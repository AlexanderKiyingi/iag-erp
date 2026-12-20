-- The HR desks the app had no records for: staff requests (trips, allowances,
-- expenses, advances, loans, letters), payment vouchers, the weekly roster,
-- casual workers, suspensions and dismissals, safety, items issued to staff,
-- notices, saved reports.
--
-- Additive: new tables, and columns on erp_disciplinary_cases. Apply it BEFORE
-- the binary that reads them.

-- One running number per kind of reference: TRV-0001, ALW-0001, PV-0001.
CREATE TABLE IF NOT EXISTS erp_reference_counters (
    prefix TEXT PRIMARY KEY,
    last   INT NOT NULL
);

-- Rates, limits and lengths of time HR sets. One row; what is absent takes the
-- default in store/hr_settings.go. Money rates have no default: nobody's per
-- diem should be a number a developer made up.
CREATE TABLE IF NOT EXISTS erp_hr_settings (
    only_row   BOOLEAN PRIMARY KEY DEFAULT true CHECK (only_row),
    data       JSONB NOT NULL DEFAULT '{}',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- What the bell shows a person.
CREATE TABLE IF NOT EXISTS erp_notices (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    title       TEXT NOT NULL,
    link        TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    read_at     TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS erp_notices_employee_idx ON erp_notices (employee_id, created_at DESC);

-- ---------------------------------------------------------------------------
-- Contracts: who confirmed, extended, renewed or ended, and why
-- ---------------------------------------------------------------------------

-- The dates themselves stay where the staff form has always kept them, in
-- erp_employees.attrs (probationEnd, contractEnd). This is the history.
CREATE TABLE IF NOT EXISTS erp_employment_events (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    action      TEXT NOT NULL CHECK (action IN ('confirmed', 'probation_extended', 'renewed', 'exit_set', 'left')),
    from_value  TEXT NOT NULL DEFAULT '',
    to_value    TEXT NOT NULL DEFAULT '',
    note        TEXT NOT NULL DEFAULT '',
    actor_employee_no TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS erp_employment_events_employee_idx
    ON erp_employment_events (employee_id, created_at DESC);

-- Somebody's last day, decided ahead of it. Applied on the day after.
CREATE TABLE IF NOT EXISTS erp_exits (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id  UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    last_day     DATE NOT NULL,
    reason       TEXT NOT NULL,
    pay_notice   BOOLEAN NOT NULL DEFAULT false,
    pay_severance BOOLEAN NOT NULL DEFAULT false,
    do_not_rehire BOOLEAN NOT NULL DEFAULT false,
    -- Who takes over the people reporting to them.
    successor_id UUID REFERENCES erp_employees (id),
    status       TEXT NOT NULL DEFAULT 'planned' CHECK (status IN ('planned', 'done', 'cancelled')),
    set_by_employee_no TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS erp_exits_planned_idx ON erp_exits (employee_id) WHERE status = 'planned';

-- ---------------------------------------------------------------------------
-- Weekly roster
-- ---------------------------------------------------------------------------

-- A day with no row is a day off. Shift codes are the ones in HR's settings.
CREATE TABLE IF NOT EXISTS erp_roster_days (
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    work_date   DATE NOT NULL,
    shift_code  TEXT NOT NULL CHECK (shift_code <> ''),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (employee_id, work_date)
);
CREATE INDEX IF NOT EXISTS erp_roster_days_date_idx ON erp_roster_days (work_date);

CREATE TABLE IF NOT EXISTS erp_roster_weeks (
    week_start   DATE PRIMARY KEY CHECK (EXTRACT(ISODOW FROM week_start) = 1),
    published_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_by_employee_no TEXT NOT NULL DEFAULT ''
);

-- ---------------------------------------------------------------------------
-- Casual workers
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_casual_workers (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    worker_no   TEXT NOT NULL UNIQUE,
    name        TEXT NOT NULL CHECK (name <> ''),
    job         TEXT NOT NULL CHECK (job <> ''),
    department_id UUID REFERENCES erp_departments (id),
    site        TEXT NOT NULL DEFAULT '',
    started_on  DATE NOT NULL,
    ended_on    DATE,
    end_reason  TEXT NOT NULL DEFAULT '',
    daily_rate  NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (daily_rate >= 0),
    piece_rate  NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (piece_rate >= 0),
    unit        TEXT NOT NULL DEFAULT '',
    phone       TEXT NOT NULL DEFAULT '',
    mobile_money TEXT NOT NULL DEFAULT '',
    nssf_no     TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'working' CHECK (status IN ('working', 'converted', 'ended')),
    -- Set when they were moved to a contract.
    employee_id UUID REFERENCES erp_employees (id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (daily_rate > 0 OR piece_rate > 0)
);

CREATE TABLE IF NOT EXISTS erp_casual_days (
    casual_id   UUID NOT NULL REFERENCES erp_casual_workers (id) ON DELETE CASCADE,
    work_date   DATE NOT NULL,
    units       NUMERIC(14, 2) NOT NULL DEFAULT 0 CHECK (units >= 0),
    -- The rates of the day, kept, so a later raise does not rewrite old wages.
    amount      NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (amount >= 0),
    recorded_by_employee_no TEXT NOT NULL DEFAULT '',
    approved_by_employee_no TEXT NOT NULL DEFAULT '',
    approved_at TIMESTAMPTZ,
    voucher_id  UUID,
    PRIMARY KEY (casual_id, work_date)
);

-- ---------------------------------------------------------------------------
-- Staff requests: trips, allowances, expenses, advances, loans, letters
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_payment_vouchers (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    voucher_no TEXT NOT NULL UNIQUE,
    method     TEXT NOT NULL CHECK (method IN ('mobile_money', 'bank_transfer', 'petty_cash')),
    paid_on    DATE NOT NULL DEFAULT CURRENT_DATE,
    total      NUMERIC(20, 2) NOT NULL DEFAULT 0,
    paid_by_employee_no TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

DO $$ BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'erp_casual_days_voucher_fk'
                   AND conrelid = 'erp_casual_days'::regclass) THEN
        ALTER TABLE erp_casual_days ADD CONSTRAINT erp_casual_days_voucher_fk
            FOREIGN KEY (voucher_id) REFERENCES erp_payment_vouchers (id);
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS erp_staff_requests (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_no  TEXT NOT NULL UNIQUE,
    kind        TEXT NOT NULL CHECK (kind IN ('trip', 'allowance', 'expense', 'advance', 'loan', 'letter')),
    -- Whose request it is: they answer for it, and may not decide it.
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    -- Which allowance, or where the trip goes.
    title       TEXT NOT NULL DEFAULT '',
    note        TEXT NOT NULL DEFAULT '',
    starts_on   DATE NOT NULL DEFAULT CURRENT_DATE,
    ends_on     DATE NOT NULL DEFAULT CURRENT_DATE,
    amount      NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (amount >= 0),
    taxable     BOOLEAN NOT NULL DEFAULT false,
    details     JSONB NOT NULL DEFAULT '{}',
    stage       TEXT NOT NULL CHECK (stage IN ('manager', 'hr', 'finance', 'director', 'to_pay', 'paid',
                                               'accounts', 'closed', 'approved', 'declined', 'withdrawn')),
    receipt_id  UUID REFERENCES erp_attachments (id) ON DELETE SET NULL,
    voucher_id  UUID REFERENCES erp_payment_vouchers (id),
    paid_on     DATE,
    -- Money given for travel, what was spent, and the report on the trip.
    accounts    JSONB,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (ends_on >= starts_on)
);
CREATE INDEX IF NOT EXISTS erp_staff_requests_employee_idx ON erp_staff_requests (employee_id, created_at DESC);
CREATE INDEX IF NOT EXISTS erp_staff_requests_stage_idx ON erp_staff_requests (stage);

-- Who an allowance is for. A supervisor can claim for a whole shift at once.
CREATE TABLE IF NOT EXISTS erp_staff_request_lines (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id  UUID NOT NULL REFERENCES erp_staff_requests (id) ON DELETE CASCADE,
    employee_id UUID REFERENCES erp_employees (id) ON DELETE CASCADE,
    casual_id   UUID REFERENCES erp_casual_workers (id) ON DELETE CASCADE,
    quantity    NUMERIC(14, 2) NOT NULL CHECK (quantity > 0),
    amount      NUMERIC(20, 2) NOT NULL CHECK (amount >= 0),
    CHECK ((employee_id IS NULL) <> (casual_id IS NULL))
);
CREATE INDEX IF NOT EXISTS erp_staff_request_lines_request_idx ON erp_staff_request_lines (request_id);

CREATE TABLE IF NOT EXISTS erp_staff_request_events (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id  UUID NOT NULL REFERENCES erp_staff_requests (id) ON DELETE CASCADE,
    action      TEXT NOT NULL,
    from_stage  TEXT NOT NULL DEFAULT '',
    to_stage    TEXT NOT NULL DEFAULT '',
    note        TEXT NOT NULL DEFAULT '',
    actor_employee_no TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS erp_staff_request_events_request_idx
    ON erp_staff_request_events (request_id, created_at);

-- ---------------------------------------------------------------------------
-- Cases: the notice and the reply, suspension, dismissal
-- ---------------------------------------------------------------------------

ALTER TABLE erp_disciplinary_cases
    ADD COLUMN IF NOT EXISTS notice_text  TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS notice_on    DATE,
    ADD COLUMN IF NOT EXISTS reply_due_on DATE,
    ADD COLUMN IF NOT EXISTS reply_text   TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS replied_on   DATE;

CREATE TABLE IF NOT EXISTS erp_suspensions (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id     UUID NOT NULL REFERENCES erp_disciplinary_cases (id) ON DELETE CASCADE,
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    starts_on   DATE NOT NULL,
    ends_on     DATE NOT NULL,
    pay_percent INT NOT NULL CHECK (pay_percent IN (50, 100)),
    reason      TEXT NOT NULL CHECK (reason <> ''),
    -- The day back at work, when it was ended.
    returned_on DATE,
    outcome     TEXT NOT NULL DEFAULT '' CHECK (outcome IN ('', 'cleared', 'after_decision', 'dismissed', 'cancelled')),
    back_pay    BOOLEAN NOT NULL DEFAULT false,
    set_by_employee_no TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Employment Act 2006, section 63: no longer than four weeks.
    CHECK (ends_on >= starts_on AND ends_on - starts_on < 28)
);
CREATE UNIQUE INDEX IF NOT EXISTS erp_suspensions_open_idx ON erp_suspensions (employee_id) WHERE outcome = '';

CREATE TABLE IF NOT EXISTS erp_dismissals (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id     UUID NOT NULL REFERENCES erp_disciplinary_cases (id) ON DELETE CASCADE,
    summary     BOOLEAN NOT NULL DEFAULT false,
    ground      TEXT NOT NULL CHECK (ground <> ''),
    last_day    DATE NOT NULL,
    pay_notice  BOOLEAN NOT NULL DEFAULT false,
    do_not_rehire BOOLEAN NOT NULL DEFAULT false,
    status      TEXT NOT NULL DEFAULT 'proposed' CHECK (status IN ('proposed', 'approved', 'returned')),
    proposed_by_employee_no TEXT NOT NULL DEFAULT '',
    decided_by_employee_no  TEXT NOT NULL DEFAULT '',
    decision_note TEXT NOT NULL DEFAULT '',
    decided_on  DATE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS erp_dismissals_live_idx ON erp_dismissals (case_id) WHERE status <> 'returned';

-- ---------------------------------------------------------------------------
-- Safety
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_safety_incidents (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    incident_no TEXT NOT NULL UNIQUE,
    kind        TEXT NOT NULL CHECK (kind IN ('near_miss', 'injury', 'property_damage')),
    severity    TEXT NOT NULL CHECK (severity IN ('low', 'medium', 'high')),
    site        TEXT NOT NULL DEFAULT '',
    happened_on DATE NOT NULL,
    description TEXT NOT NULL CHECK (description <> ''),
    days_lost   INT NOT NULL DEFAULT 0 CHECK (days_lost >= 0),
    fix         TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'closed')),
    reported_by_employee_id UUID REFERENCES erp_employees (id),
    closed_on   DATE,
    closed_by_employee_no TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- The work outcome only. A diagnosis or a test result has no column on purpose.
CREATE TABLE IF NOT EXISTS erp_medical_checks (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    checked_on  DATE NOT NULL,
    outcome     TEXT NOT NULL CHECK (outcome IN ('fit', 'fit_with_limits', 'not_fit')),
    next_due_on DATE NOT NULL,
    recorded_by_employee_no TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (next_due_on > checked_on)
);
CREATE INDEX IF NOT EXISTS erp_medical_checks_employee_idx ON erp_medical_checks (employee_id, checked_on DESC);

-- ---------------------------------------------------------------------------
-- Items issued to staff
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_staff_items (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tag         TEXT NOT NULL CHECK (tag <> ''),
    name        TEXT NOT NULL CHECK (name <> ''),
    kind        TEXT NOT NULL DEFAULT 'other' CHECK (kind IN ('device', 'protective_gear', 'key', 'other')),
    condition   TEXT NOT NULL DEFAULT 'good' CHECK (condition IN ('new', 'good', 'worn', 'damaged', 'lost')),
    -- Retired rather than deleted: who held it is somebody's record.
    active      BOOLEAN NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS erp_staff_items_tag_idx ON erp_staff_items (lower(tag));

CREATE TABLE IF NOT EXISTS erp_staff_item_issues (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    item_id     UUID NOT NULL REFERENCES erp_staff_items (id) ON DELETE CASCADE,
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    issued_on   DATE NOT NULL DEFAULT CURRENT_DATE,
    returned_on DATE,
    condition_back TEXT NOT NULL DEFAULT '',
    issued_by_employee_no TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS erp_staff_item_issues_open_idx
    ON erp_staff_item_issues (item_id) WHERE returned_on IS NULL;

-- ---------------------------------------------------------------------------
-- Reports people built, and when they want them
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS erp_saved_reports (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    name        TEXT NOT NULL CHECK (name <> ''),
    definition  JSONB NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS erp_report_schedules (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    -- A library report's key, or a saved report.
    report_key  TEXT NOT NULL DEFAULT '',
    saved_report_id UUID REFERENCES erp_saved_reports (id) ON DELETE CASCADE,
    title       TEXT NOT NULL CHECK (title <> ''),
    frequency   TEXT NOT NULL CHECK (frequency IN ('daily', 'weekly', 'monthly')),
    next_on     DATE NOT NULL,
    last_sent_on DATE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK ((report_key = '') <> (saved_report_id IS NULL))
);
CREATE INDEX IF NOT EXISTS erp_report_schedules_due_idx ON erp_report_schedules (next_on);
