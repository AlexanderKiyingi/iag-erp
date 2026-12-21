-- Leave carry-over: one rule, used everywhere.
--
-- Leave policies (carry-forward: none, capped or uncapped; a cap; an expiry)
-- were rows in the generic erp_hr_module_records 'settings' list that only the
-- HR app read. The service carried leave over by erp_leave_types
-- .carry_over_max_days instead, which nothing could set, so it carried
-- nothing: the app showed carried days the service then refused to book.
-- erp_leave_policies is now the rule the service reads, and the HR app edits.

CREATE TABLE IF NOT EXISTS erp_leave_policies (
    id                         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name                       TEXT NOT NULL CHECK (name <> ''),
    -- The leave type it is for, by name or code ("Annual"); empty is every type.
    leave_type                 TEXT NOT NULL DEFAULT '',
    -- Empty is everyone; otherwise it applies only to that employment type
    -- or department (code or name).
    employment_type            TEXT NOT NULL DEFAULT '',
    department                 TEXT NOT NULL DEFAULT '',
    accrual                    TEXT NOT NULL DEFAULT 'Fixed annual',
    annual_grant               NUMERIC(6, 2),
    carry_forward              TEXT NOT NULL DEFAULT 'none' CHECK (carry_forward IN ('none', 'capped', 'uncapped')),
    carry_forward_cap          NUMERIC(6, 2) NOT NULL DEFAULT 0 CHECK (carry_forward_cap >= 0),
    -- Carried days not taken within this many months of 1 January lapse; 0 never.
    carry_forward_expiry_months INTEGER NOT NULL DEFAULT 0 CHECK (carry_forward_expiry_months BETWEEN 0 AND 12),
    encashment                 BOOLEAN NOT NULL DEFAULT FALSE,
    blackout_start             DATE,
    blackout_end               DATE,
    blackout_note              TEXT NOT NULL DEFAULT '',
    status                     TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'inactive')),
    notes                      TEXT NOT NULL DEFAULT '',
    created_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- What HR entered in the app, row by row so one bad value is skipped instead
-- of stopping the service from starting.
DO $$
DECLARE
    r RECORD;
    d JSONB;
BEGIN
    FOR r IN
        SELECT data, created_at FROM erp_hr_module_records
        WHERE module = 'settings'
          AND COALESCE(data->>'_entity', '') = ''
          AND data ? 'carryForward'
          AND COALESCE(trim(data->>'name'), '') <> ''
    LOOP
        d := r.data;
        BEGIN
            INSERT INTO erp_leave_policies (name, leave_type, employment_type, department, accrual, annual_grant,
                carry_forward, carry_forward_cap, carry_forward_expiry_months, encashment,
                blackout_start, blackout_end, blackout_note, status, notes, created_at)
            VALUES (
                left(trim(d->>'name'), 120),
                COALESCE(trim(d->>'leaveType'), ''),
                COALESCE(trim(d->>'employmentType'), ''),
                COALESCE(trim(d->>'department'), ''),
                COALESCE(NULLIF(trim(d->>'accrual'), ''), 'Fixed annual'),
                NULLIF(regexp_replace(COALESCE(d->>'annualGrant', ''), '[^0-9.]', '', 'g'), '')::numeric,
                CASE lower(COALESCE(d->>'carryForward', ''))
                    WHEN 'capped' THEN 'capped' WHEN 'uncapped' THEN 'uncapped' ELSE 'none' END,
                COALESCE(NULLIF(regexp_replace(COALESCE(d->>'carryForwardCap', ''), '[^0-9.]', '', 'g'), '')::numeric, 0),
                LEAST(12, COALESCE(NULLIF(regexp_replace(COALESCE(d->>'carryForwardExpiryMonths', ''), '[^0-9]', '', 'g'), '')::int, 0)),
                lower(COALESCE(d->>'encashment', '')) = 'yes',
                CASE WHEN COALESCE(d->>'blackoutStart', '') ~ '^\d{4}-\d{2}-\d{2}' THEN left(d->>'blackoutStart', 10)::date END,
                CASE WHEN COALESCE(d->>'blackoutEnd', '') ~ '^\d{4}-\d{2}-\d{2}' THEN left(d->>'blackoutEnd', 10)::date END,
                COALESCE(d->>'blackoutNote', ''),
                CASE WHEN lower(COALESCE(d->>'status', 'active')) ~ '(inactive|disabled|archived|cancelled)' THEN 'inactive' ELSE 'active' END,
                COALESCE(d->>'notes', ''),
                r.created_at);
        EXCEPTION WHEN data_exception OR check_violation THEN
            RAISE NOTICE 'leave policy % skipped: %', d->>'name', SQLERRM;
        END;
    END LOOP;
END $$;

-- HR's own figure for what one person carried into one year, with the reason.
-- It replaces what the policy works out; expiry still applies.
CREATE TABLE IF NOT EXISTS erp_leave_carry_adjustments (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id            UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    leave_type_id          UUID NOT NULL REFERENCES erp_leave_types (id) ON DELETE CASCADE,
    accrual_year           INTEGER NOT NULL,
    days                   NUMERIC(6, 2) NOT NULL CHECK (days >= 0),
    reason                 TEXT NOT NULL CHECK (reason <> ''),
    set_by_employee_no     TEXT NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (employee_id, leave_type_id, accrual_year)
);

-- The days HR typed on employee records ("Annual leave carried forward") were
-- what each person brought into this year, before the service worked it out.
-- They become this year's adjustments so nobody's balance moves.
DO $$
DECLARE
    r RECORD;
    annual UUID;
BEGIN
    SELECT id INTO annual FROM erp_leave_types WHERE code = 'ANNUAL';
    IF annual IS NULL THEN
        RETURN;
    END IF;
    FOR r IN
        SELECT id, attrs->>'leaveCarried' AS carried FROM erp_employees
        WHERE COALESCE(attrs->>'leaveCarried', '') ~ '^\s*[0-9]+(\.[0-9]+)?\s*$'
    LOOP
        IF trim(r.carried)::numeric > 0 THEN
            INSERT INTO erp_leave_carry_adjustments (employee_id, leave_type_id, accrual_year, days, reason)
            VALUES (r.id, annual, EXTRACT(YEAR FROM (NOW() AT TIME ZONE 'Africa/Kampala'))::int, LEAST(trim(r.carried)::numeric, 9999),
                    'Carried forward as entered on the employee record')
            ON CONFLICT DO NOTHING;
        END IF;
    END LOOP;
END $$;
