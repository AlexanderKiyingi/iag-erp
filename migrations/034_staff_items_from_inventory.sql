-- Items issued to staff come from inventory (the warehouse's asset register
-- and stock). HR still keeps who holds what; the store keeps the items.
--
-- erp_staff_items gains where an item came from: 'inventory' (issued from the
-- warehouse register, tag and name are the store's) or 'hr' (typed in here
-- before this, kept as they are). Counted gear given from stock (gloves,
-- boots) is not returned, so it is a separate record of what each person was
-- given, with the store's issue number.

ALTER TABLE erp_staff_items ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'hr';
ALTER TABLE erp_staff_items ADD COLUMN IF NOT EXISTS sku TEXT NOT NULL DEFAULT '';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'erp_staff_items'::regclass AND conname = 'erp_staff_items_source_check'
    ) THEN
        ALTER TABLE erp_staff_items ADD CONSTRAINT erp_staff_items_source_check CHECK (source IN ('hr', 'inventory'));
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS erp_staff_stock_issues (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    employee_id           UUID NOT NULL REFERENCES erp_employees (id) ON DELETE CASCADE,
    sku                   TEXT NOT NULL,
    name                  TEXT NOT NULL,
    uom                   TEXT NOT NULL DEFAULT 'ea',
    qty                   NUMERIC(12, 3) NOT NULL CHECK (qty > 0),
    -- The store's issue number (ISS-…): where the stock left from.
    issue_no              TEXT NOT NULL DEFAULT '',
    issued_on             DATE NOT NULL DEFAULT CURRENT_DATE,
    issued_by_employee_no TEXT NOT NULL DEFAULT '',
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS erp_staff_stock_issues_employee_idx ON erp_staff_stock_issues (employee_id, issued_on DESC);
