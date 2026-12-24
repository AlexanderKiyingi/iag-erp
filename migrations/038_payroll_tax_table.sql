-- 038: the PAYE table a payroll run used, and where it came from.
--
-- Finance defines the PAYE table in force ("2023" or "2026", decision
-- 2026-12-22) and sends it here; the run takes it from the setting below. While
-- Finance has not set one -- or has never reached this service -- the pay
-- date picks the table, as before, and the run says so.
--
-- erp_payroll_tax_table_setting holds the last value Finance sent, kept so a
-- Finance outage does not stop payroll. Runs and payslips record the table
-- actually used. Additive and idempotent.
CREATE TABLE IF NOT EXISTS erp_payroll_tax_table_setting (
    only_row        BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (only_row),
    -- '' means Finance cleared it: the pay date picks again.
    tax_table       TEXT NOT NULL DEFAULT '' CHECK (tax_table IN ('', '2023', '2026')),
    -- The scale applies to pay periods ending on or after this date.
    effective_from  DATE,
    set_by          TEXT NOT NULL DEFAULT '',
    set_at          TIMESTAMPTZ,
    received_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE erp_payroll_runs
    ADD COLUMN IF NOT EXISTS tax_table TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS tax_table_default TEXT NOT NULL DEFAULT '',
    -- 'finance' (Finance's setting) or 'pay_date' (Finance had not set one).
    ADD COLUMN IF NOT EXISTS tax_table_source TEXT NOT NULL DEFAULT '',
    -- When this service last heard the setting from Finance, if it used it.
    ADD COLUMN IF NOT EXISTS tax_table_read_at TIMESTAMPTZ;

ALTER TABLE erp_payslips
    ADD COLUMN IF NOT EXISTS tax_table TEXT NOT NULL DEFAULT '';

-- Runs computed here before the setting existed used the date's table: say so.
UPDATE erp_payroll_runs r
   SET tax_table = t.code, tax_table_default = t.code, tax_table_source = 'pay_date'
  FROM (SELECT r2.id, to_char(MAX(b.effective_from), 'YYYY') AS code
          FROM erp_payroll_runs r2
          JOIN erp_tax_bands b ON b.scheme = 'UG_PAYE_MONTHLY'
           AND b.effective_from <= (to_date(r2.period || '-01', 'YYYY-MM-DD') + INTERVAL '1 month - 1 day')::date
         WHERE r2.source = 'computed' AND r2.tax_table = ''
         GROUP BY r2.id) t
 WHERE r.id = t.id AND r.tax_table = '';

UPDATE erp_payslips p
   SET tax_table = r.tax_table
  FROM erp_payroll_runs r
 WHERE p.run_id = r.id AND p.tax_table = '' AND r.tax_table <> '';
