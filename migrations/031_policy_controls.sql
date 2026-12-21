-- 031: the seven policy controls agreed on 2026-12-21.

-- Approval limits and money rates change only when somebody other than HR
-- confirms: the director for limits, Finance for rates. A change waits here.
CREATE TABLE IF NOT EXISTS erp_hr_setting_changes (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    change_no   TEXT NOT NULL UNIQUE,
    kind        TEXT NOT NULL CHECK (kind IN ('limits', 'rates')),
    previous    JSONB NOT NULL,
    proposed    JSONB NOT NULL,
    proposed_by_employee_no TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'withdrawn')),
    decided_by_employee_no TEXT NOT NULL DEFAULT '',
    decision_note TEXT NOT NULL DEFAULT '',
    decided_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- One change of each kind waits at a time; a new one replaces it.
CREATE UNIQUE INDEX IF NOT EXISTS erp_hr_setting_changes_one_pending
    ON erp_hr_setting_changes (kind) WHERE status = 'pending';

-- HR can hand a request waiting on a manager to somebody else.
ALTER TABLE erp_staff_requests ADD COLUMN IF NOT EXISTS assigned_to_employee_no TEXT NOT NULL DEFAULT '';

-- Past six months a casual worker's days are refused unless HR extends the
-- engagement, with a reason, or moves them to a contract.
ALTER TABLE erp_casual_workers ADD COLUMN IF NOT EXISTS extended_until DATE;
ALTER TABLE erp_casual_workers ADD COLUMN IF NOT EXISTS extension_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_casual_workers ADD COLUMN IF NOT EXISTS extended_by_employee_no TEXT NOT NULL DEFAULT '';
