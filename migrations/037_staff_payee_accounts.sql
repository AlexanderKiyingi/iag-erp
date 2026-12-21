-- Where staff money is paid to (decision 2026-12-22).
--
-- Finance pays every kind of staff money (migration 035) but holds no staff
-- bank or mobile-money details: HR does. This is where HR keeps them, one
-- account per person at a time, with a history.
--
-- A person's details are entered by one HR person and confirmed by another
-- (never the person who entered them, and never the payee). Only confirmed
-- details leave this service, and only to Finance's own service sign-in. A
-- change is a new row: the confirmed row it replaces becomes 'superseded' and
-- stays, so what was paid where is always explainable. Nothing is deleted.
--
-- seq is the number Finance reads by ("everything after the last number I
-- saw"). It is given when a row is confirmed, and again by a resend, so a
-- resend reaches a Finance that lost its copy.
--
-- Casual workers are paid to the same way (decision 2026-12-22): the person is
-- a casual worker's worker_no instead of an employee's number, with the same
-- rules. Big seasonal rosters come in as a batch (PYB-2026-0001): one
-- submission for a site, many entries, confirmed in one action by somebody
-- who is neither the submitter nor a payee in it.
--
-- A number that two people hold is allowed but flagged (decision 2026-12-22):
-- the confirmer is shown who else holds it and may confirm only with a reason
-- (shared_reason, also written to the events). Shared numbers are found by the
-- keyed fingerprint, never by opening anything.
--
-- A site supervisor (erp.change_payee_accounts_site) may enter details only for
-- casual workers at the sites assigned to them here. Central HR (erp.change_payee_accounts)
-- is unscoped and is the one who assigns sites. Every change is kept.
--
-- Safe to run twice. Nothing is sent until STAFF_PAYEE_SYNC_ENABLED is on.

CREATE SEQUENCE IF NOT EXISTS erp_staff_payee_feed_seq;

CREATE TABLE IF NOT EXISTS erp_staff_payee_batches (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- PYB-2026-0001: what people say aloud; the id never shows.
    ref                      TEXT NOT NULL UNIQUE,
    site                     TEXT NOT NULL DEFAULT '',
    note                     TEXT NOT NULL DEFAULT '',
    submitted_by_employee_no TEXT NOT NULL,
    submitted_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS erp_staff_payee_accounts (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- PAYEE-0001: what people say aloud; the id never shows.
    ref                    TEXT NOT NULL UNIQUE,
    -- Exactly one of employee_id and casual_id: who is paid.
    employee_id            UUID REFERENCES erp_employees (id),
    casual_id              UUID REFERENCES erp_casual_workers (id),
    batch_id               UUID REFERENCES erp_staff_payee_batches (id),
    method                 TEXT NOT NULL CHECK (method IN ('bank', 'mobile_money')),
    -- Bank: the bank's name. Mobile money: the provider's name (MTN Mobile Money).
    bank_name              TEXT NOT NULL DEFAULT '',
    branch                 TEXT NOT NULL DEFAULT '',
    account_name           TEXT NOT NULL CHECK (account_name <> ''),
    -- The account number, or the wallet's phone number for mobile money, is
    -- never stored in the clear. The service seals it (AES-256-GCM, key from
    -- STAFF_PAYEE_ENCRYPTION_KEY; value = '<key id>:<sealed>'). What stays
    -- readable: the last four, for display, and a keyed fingerprint (HMAC-SHA256
    -- of the normalised number) so identical details are recognised without
    -- opening anything.
    account_enc            TEXT,
    account_last4          TEXT NOT NULL DEFAULT '',
    account_hash           TEXT NOT NULL DEFAULT '',
    -- Plaintext from an earlier form of this migration. Never written by the
    -- service; the service seals what it finds here at boot and empties it.
    account_number         TEXT,
    swift_bic              TEXT NOT NULL DEFAULT '',
    provider               TEXT NOT NULL DEFAULT '' CHECK (provider IN ('', 'mtn', 'airtel')),
    currency               TEXT NOT NULL DEFAULT 'UGX',
    status                 TEXT NOT NULL DEFAULT 'pending'
                           CHECK (status IN ('pending', 'confirmed', 'rejected', 'withdrawn', 'superseded', 'retired')),
    entered_by_employee_no TEXT NOT NULL,
    entered_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    decided_by_employee_no TEXT NOT NULL DEFAULT '',
    decided_at             TIMESTAMPTZ,
    decision_note          TEXT NOT NULL DEFAULT '',
    confirmed_at           TIMESTAMPTZ,
    -- What Finance reads by. Set on confirm and on resend, never on a row that
    -- was not confirmed.
    seq                    BIGINT UNIQUE,
    CONSTRAINT erp_staff_payee_one_payee CHECK ((employee_id IS NULL) <> (casual_id IS NULL)),
    CONSTRAINT erp_staff_payee_number_held CHECK (account_enc IS NOT NULL OR account_number IS NOT NULL),
    CONSTRAINT erp_staff_payee_method_fields CHECK (
        (method = 'bank' AND bank_name <> '' AND provider = '')
        OR (method = 'mobile_money' AND provider <> ''))
);

-- Where an earlier form of this migration already ran.
ALTER TABLE erp_staff_payee_accounts ADD COLUMN IF NOT EXISTS casual_id UUID REFERENCES erp_casual_workers (id);
ALTER TABLE erp_staff_payee_accounts ADD COLUMN IF NOT EXISTS batch_id UUID REFERENCES erp_staff_payee_batches (id);
ALTER TABLE erp_staff_payee_accounts ALTER COLUMN employee_id DROP NOT NULL;
ALTER TABLE erp_staff_payee_accounts ADD COLUMN IF NOT EXISTS account_enc TEXT;
ALTER TABLE erp_staff_payee_accounts ADD COLUMN IF NOT EXISTS account_last4 TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_staff_payee_accounts ADD COLUMN IF NOT EXISTS account_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_staff_payee_accounts ALTER COLUMN account_number DROP NOT NULL;
DO $$ BEGIN
    ALTER TABLE erp_staff_payee_accounts ADD CONSTRAINT erp_staff_payee_one_payee CHECK ((employee_id IS NULL) <> (casual_id IS NULL));
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;
DO $$ BEGIN
    ALTER TABLE erp_staff_payee_accounts ADD CONSTRAINT erp_staff_payee_number_held CHECK (account_enc IS NOT NULL OR account_number IS NOT NULL);
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

-- One change waits at a time per person, and one set of details is in force.
CREATE UNIQUE INDEX IF NOT EXISTS erp_staff_payee_one_pending
    ON erp_staff_payee_accounts (employee_id) WHERE status = 'pending';
CREATE UNIQUE INDEX IF NOT EXISTS erp_staff_payee_one_confirmed
    ON erp_staff_payee_accounts (employee_id) WHERE status = 'confirmed';
CREATE UNIQUE INDEX IF NOT EXISTS erp_staff_payee_casual_one_pending
    ON erp_staff_payee_accounts (casual_id) WHERE status = 'pending';
CREATE UNIQUE INDEX IF NOT EXISTS erp_staff_payee_casual_one_confirmed
    ON erp_staff_payee_accounts (casual_id) WHERE status = 'confirmed';
CREATE INDEX IF NOT EXISTS erp_staff_payee_casual_idx ON erp_staff_payee_accounts (casual_id, entered_at);
CREATE INDEX IF NOT EXISTS erp_staff_payee_batch_idx ON erp_staff_payee_accounts (batch_id) WHERE batch_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS erp_staff_payee_employee_idx ON erp_staff_payee_accounts (employee_id, entered_at);

-- Who did what to a person's details, and when. Account numbers are never written here.
CREATE TABLE IF NOT EXISTS erp_staff_payee_events (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        UUID NOT NULL REFERENCES erp_staff_payee_accounts (id),
    action            TEXT NOT NULL,
    actor_employee_no TEXT NOT NULL DEFAULT '',
    note              TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS erp_staff_payee_events_account_idx ON erp_staff_payee_events (account_id, created_at);

-- A number held by two people: why the confirmer said that is right.
ALTER TABLE erp_staff_payee_accounts ADD COLUMN IF NOT EXISTS shared_reason TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS erp_staff_payee_hash_idx ON erp_staff_payee_accounts (account_hash)
    WHERE account_hash <> '' AND status IN ('pending', 'confirmed');

-- Which sites a person may enter casual workers' payment details for. The
-- person is the staff number the service already knows them by (the one written
-- as entered_by_employee_no); a site is the casual worker's site text.
CREATE TABLE IF NOT EXISTS erp_staff_payee_sites (
    employee_no          TEXT NOT NULL,
    site                 TEXT NOT NULL CHECK (site <> ''),
    assigned_by_employee_no TEXT NOT NULL DEFAULT '',
    assigned_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS erp_staff_payee_sites_one ON erp_staff_payee_sites (employee_no, LOWER(site));

CREATE TABLE IF NOT EXISTS erp_staff_payee_site_events (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_no       TEXT NOT NULL,
    action            TEXT NOT NULL CHECK (action IN ('added', 'removed')),
    site              TEXT NOT NULL,
    actor_employee_no TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS erp_staff_payee_site_events_idx ON erp_staff_payee_site_events (employee_no, created_at);
