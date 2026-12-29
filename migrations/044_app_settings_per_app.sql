-- Settings of the other IAG apps (Project Manager first).
--
-- They were sent to the legacy Go API, which refuses a platform session, so
-- nothing changed on an app's Settings page was kept. erp_app_settings holds
-- the HR app's own; these are kept apart, one row per app and setting.
CREATE TABLE IF NOT EXISTS erp_app_settings_per_app (
    app         TEXT NOT NULL,
    name        TEXT NOT NULL,
    value       JSONB NOT NULL,
    revision    BIGINT NOT NULL DEFAULT 1,
    updated_by  TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (app, name)
);
