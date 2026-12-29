-- Change history of the other IAG apps (Fleet, Project Manager, ...).
--
-- Their own services keep no record of who changed what, and the apps wrote
-- theirs to the legacy Go API, which refuses a platform session: nothing was
-- kept. It lives here beside the HR app's trail, one row per saved change,
-- each naming its app.
CREATE TABLE IF NOT EXISTS erp_app_changes (
    id            BIGSERIAL PRIMARY KEY,
    logged_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    app           TEXT NOT NULL,
    user_id       TEXT NOT NULL,
    user_name     TEXT NOT NULL DEFAULT '',
    user_email    TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL,
    module        TEXT NOT NULL DEFAULT '',
    entity        TEXT NOT NULL DEFAULT '',
    record_label  TEXT NOT NULL DEFAULT '',
    details       TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS erp_app_changes_app_idx ON erp_app_changes (app, logged_at DESC, id DESC);

-- Evidence, like erp_change_trail: never edited or removed.
DROP TRIGGER IF EXISTS erp_app_changes_append_only ON erp_app_changes;
CREATE TRIGGER erp_app_changes_append_only
    BEFORE UPDATE OR DELETE ON erp_app_changes
    FOR EACH ROW EXECUTE FUNCTION erp_refuse_rewrite();
