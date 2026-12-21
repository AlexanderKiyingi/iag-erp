-- Celebrations: birthday, work-anniversary and holiday messages, and one
-- holiday calendar.
--
-- Holidays lived in two places. The leave calculation, the roster and My desk
-- read erp_setup_items (item_type 'holiday', seeded with 2026 only), while the
-- HR app's Holidays page read and wrote erp_hr_module_records (module
-- 'holidays'). A holiday HR typed into the app never reached the calendar, and
-- the seeded ones never showed in the app. erp_holidays is now the one list:
-- both old sources are copied in, and the service reads only this table.

CREATE TABLE IF NOT EXISTS erp_holidays (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        TEXT NOT NULL CHECK (name <> ''),
    on_date     DATE NOT NULL,
    kind        TEXT NOT NULL DEFAULT 'Public' CHECK (kind IN ('Public', 'Company', 'Religious')),
    site        TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'inactive')),
    notes       TEXT NOT NULL DEFAULT '',
    -- Send everyone a greeting for it (when celebrations are switched on).
    greet       BOOLEAN NOT NULL DEFAULT FALSE,
    -- The greeting for this holiday; empty uses the general holiday message.
    greeting    TEXT NOT NULL DEFAULT '',
    -- The date is an estimate (a lunar holiday) until the gazette confirms it.
    to_confirm  BOOLEAN NOT NULL DEFAULT FALSE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS erp_holidays_name_date_key ON erp_holidays (on_date, lower(name));
CREATE INDEX IF NOT EXISTS erp_holidays_active_date_idx ON erp_holidays (on_date) WHERE status = 'active';

-- The seeded calendar. "Eid al-Fitr (confirm)" keeps its name without the
-- marker, and the marker becomes the flag.
INSERT INTO erp_holidays (name, on_date, kind, status, notes, to_confirm, created_at)
SELECT trim(regexp_replace(s.name, '\s*\(confirm\)\s*$', '', 'i')),
       s.effective_date,
       'Public',
       CASE WHEN lower(s.status) = 'active' THEN 'active' ELSE 'inactive' END,
       CASE WHEN s.description = 'Uganda public holiday' THEN '' ELSE s.description END,
       s.name ~* '\(confirm\)\s*$' OR s.description ILIKE '%confirm%',
       s.created_at
FROM erp_setup_items s
WHERE s.item_type = 'holiday' AND s.effective_date IS NOT NULL
ON CONFLICT DO NOTHING;

-- What HR entered in the app. Row by row, so one impossible date (31 June)
-- is skipped instead of stopping the service from starting.
DO $$
DECLARE
    r RECORD;
BEGIN
    FOR r IN
        SELECT data, status, created_at FROM erp_hr_module_records
        WHERE module = 'holidays'
          AND COALESCE(trim(data->>'name'), '') <> ''
          AND COALESCE(data->>'date', '') ~ '^\d{4}-\d{2}-\d{2}'
    LOOP
        BEGIN
            INSERT INTO erp_holidays (name, on_date, kind, site, status, notes, created_at)
            VALUES (
                left(trim(r.data->>'name'), 80),
                left(r.data->>'date', 10)::date,
                CASE WHEN r.data->>'kind' IN ('Public', 'Company', 'Religious') THEN r.data->>'kind' ELSE 'Public' END,
                COALESCE(r.data->>'site', ''),
                CASE WHEN lower(COALESCE(r.data->>'status', r.status, 'active')) = 'inactive' THEN 'inactive' ELSE 'active' END,
                COALESCE(r.data->>'notes', ''),
                r.created_at)
            ON CONFLICT DO NOTHING;
        EXCEPTION WHEN invalid_datetime_format OR datetime_field_overflow THEN
            RAISE NOTICE 'holiday % skipped: % is not a date', r.data->>'name', r.data->>'date';
        END;
    END LOOP;
END $$;

-- What celebrations send, and when. One row.
CREATE TABLE IF NOT EXISTS erp_celebration_settings (
    id                     BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),
    data                   JSONB NOT NULL,
    updated_by_employee_no TEXT NOT NULL DEFAULT '',
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Every message sent, so each goes out once however often the job runs.
-- about is the person's employee number, or the holiday's id.
CREATE TABLE IF NOT EXISTS erp_celebration_log (
    id          BIGSERIAL PRIMARY KEY,
    kind        TEXT NOT NULL CHECK (kind IN ('birthday', 'anniversary', 'holiday')),
    about       TEXT NOT NULL,
    on_date     DATE NOT NULL,
    recipient   TEXT NOT NULL,
    role        TEXT NOT NULL CHECK (role IN ('person', 'manager', 'hr', 'everyone')),
    channel     TEXT NOT NULL CHECK (channel IN ('notice', 'email')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (kind, about, on_date, recipient, channel)
);

CREATE INDEX IF NOT EXISTS erp_celebration_log_on_idx ON erp_celebration_log (on_date DESC);
