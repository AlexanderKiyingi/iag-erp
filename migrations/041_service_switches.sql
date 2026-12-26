-- HR service switches HR changes in the HR app's Settings.
--
-- Each switch (payroll on/off, record scope, work week, ...) was a Railway
-- variable read once at start-up: changing one needed Railway access and a
-- redeploy, and left no record of who did it. A value saved here wins over the
-- variable; with nothing saved the variable (or the built-in default) applies.

CREATE TABLE IF NOT EXISTS erp_service_settings (
    key            TEXT PRIMARY KEY,
    value          TEXT NOT NULL,
    revision       BIGINT NOT NULL DEFAULT 1,
    saved_by       TEXT NOT NULL DEFAULT '',
    saved_by_name  TEXT NOT NULL DEFAULT '',
    reason         TEXT NOT NULL DEFAULT '',
    saved_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Every change, applied at once or waiting for a second person. This is the
-- history the Settings page shows. new_value NULL with action 'reset' hands the
-- switch back to the Railway variable.
CREATE SEQUENCE IF NOT EXISTS erp_service_setting_change_no;

CREATE TABLE IF NOT EXISTS erp_service_setting_changes (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    change_no         TEXT NOT NULL UNIQUE,
    key               TEXT NOT NULL,
    action            TEXT NOT NULL CHECK (action IN ('set', 'reset')),
    old_value         TEXT NOT NULL DEFAULT '',
    new_value         TEXT,
    reason            TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL CHECK (status IN ('applied', 'pending', 'approved', 'rejected', 'withdrawn', 'replaced')),
    confirm_desk      TEXT NOT NULL DEFAULT '',
    proposed_by       TEXT NOT NULL,
    proposed_by_name  TEXT NOT NULL DEFAULT '',
    decided_by        TEXT NOT NULL DEFAULT '',
    decided_by_name   TEXT NOT NULL DEFAULT '',
    decision_note     TEXT NOT NULL DEFAULT '',
    decided_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS erp_service_setting_changes_key_idx
    ON erp_service_setting_changes (key, created_at DESC);

-- At most one change waits per switch; a newer proposal replaces it.
CREATE UNIQUE INDEX IF NOT EXISTS erp_service_setting_changes_one_pending
    ON erp_service_setting_changes (key) WHERE status = 'pending';
