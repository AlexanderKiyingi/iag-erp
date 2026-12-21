-- Punches from attendance devices (fingerprint, face, card terminals).
--
-- erp_attendance_records holds one row per person per day: the day's
-- clock-in and clock-out. A device produces many punches a day -- in, out to
-- lunch, back, out -- and the row cannot hold them. So the punches get their
-- own table, and the day's row is worked out from them. When someone disputes
-- a day, the punches are the evidence, and the day can be worked out again.
--
-- The punches arrive from iag-access-devices, which receives them from the
-- devices. A device resends whatever it has not had acknowledged, so the same
-- punch can arrive more than once. (device_serial, device_event_key) is the
-- device's own identity for the punch and makes a resend a no-op.
--
-- Fingerprint and face templates never come here. A punch says who, when,
-- where and how they verified, nothing more.

CREATE TABLE IF NOT EXISTS erp_attendance_punches (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id      UUID NOT NULL REFERENCES erp_employees(id),
    device_serial    TEXT NOT NULL CHECK (btrim(device_serial) <> ''),
    device_event_key TEXT NOT NULL CHECK (btrim(device_event_key) <> ''),
    punched_at       TIMESTAMPTZ NOT NULL,
    -- The work date in the site's local time, stored rather than computed so
    -- that a later change of timezone setting cannot move old punches.
    work_date        DATE NOT NULL,
    direction        TEXT NOT NULL DEFAULT '' CHECK (direction IN ('in', 'out', '')),
    verify_mode      TEXT NOT NULL DEFAULT '',
    device_name      TEXT NOT NULL DEFAULT '',
    site             TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (device_serial, device_event_key)
);

CREATE INDEX IF NOT EXISTS erp_attendance_punches_day_idx
    ON erp_attendance_punches (employee_id, work_date, punched_at);

-- Where the day's row came from, and whether HR has corrected it.
--
-- source: device | phone | manual | import. Blank on rows written before this
-- migration; nothing reads blank as any of the four.
--
-- locked_by_hr: set when an HR officer edits or imports the day. A device
-- punch that arrives later is still stored above, but it does not change a
-- day HR has settled. Otherwise a terminal that was offline for a week would
-- quietly undo a week of corrections when it reconnected.
ALTER TABLE erp_attendance_records
    ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS locked_by_hr BOOLEAN NOT NULL DEFAULT false;
