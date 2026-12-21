-- Staff money is paid by Finance (decision 2026-12-21).
--
-- HR approves expense claims, trips, allowances, advances, loans and casual
-- wages; Finance books what it owes, pays it from its own bank or till, and
-- tells HR. This table is what HR has handed Finance: one row per person and
-- item, numbered in the order it was handed over, so Finance can read what is
-- new since the last number it saw.
--
-- The amounts say how Finance books the row. Finance debits the expense and the
-- advance, credits the advance it clears and what it owes the person:
--   expense + advance = clear_advance + payable
-- A trip's per diem is expense and its travel money an advance; a trip's
-- accounts turn the advance into expense with nothing to pay.
--
-- Nothing is written here until STAFF_PAYMENTS_IN_FINANCE is switched on.

CREATE TABLE IF NOT EXISTS erp_finance_payables (
    seq               BIGSERIAL PRIMARY KEY,
    key               TEXT NOT NULL UNIQUE,
    kind              TEXT NOT NULL CHECK (kind IN ('expense', 'trip', 'allowance', 'advance', 'loan', 'casual_wages', 'trip_accounts')),
    request_id        UUID REFERENCES erp_staff_requests (id),
    casual_id         UUID REFERENCES erp_casual_workers (id),
    work_date         DATE,
    reference         TEXT NOT NULL,
    title             TEXT NOT NULL DEFAULT '',
    payee_name        TEXT NOT NULL,
    employee_no       TEXT NOT NULL DEFAULT '',
    worker_no         TEXT NOT NULL DEFAULT '',
    payee_user_id     UUID,
    department        TEXT NOT NULL DEFAULT '',
    category          TEXT NOT NULL DEFAULT '',
    taxable           BOOLEAN NOT NULL DEFAULT false,
    expense           NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (expense >= 0),
    advance           NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (advance >= 0),
    clear_advance     NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (clear_advance >= 0),
    payable           NUMERIC(20, 2) NOT NULL DEFAULT 0 CHECK (payable >= 0),
    currency          TEXT NOT NULL DEFAULT 'UGX',
    -- Who approved or recorded it: Finance refuses a payment by any of them.
    approver_user_ids UUID[] NOT NULL DEFAULT '{}',
    note              TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Filled when Finance says it paid.
    payment_no        TEXT NOT NULL DEFAULT '',
    paid_on           DATE,
    paid_method       TEXT NOT NULL DEFAULT '',
    paid_at           TIMESTAMPTZ,
    CONSTRAINT erp_finance_payables_balances CHECK (expense + advance = clear_advance + payable)
);

CREATE INDEX IF NOT EXISTS erp_finance_payables_request_idx ON erp_finance_payables (request_id) WHERE request_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS erp_finance_payables_casual_idx ON erp_finance_payables (casual_id, work_date) WHERE casual_id IS NOT NULL;

-- Finance's payment number, on what it paid.
ALTER TABLE erp_staff_requests ADD COLUMN IF NOT EXISTS finance_payment_no TEXT NOT NULL DEFAULT '';
ALTER TABLE erp_casual_days ADD COLUMN IF NOT EXISTS finance_payment_no TEXT NOT NULL DEFAULT '';
