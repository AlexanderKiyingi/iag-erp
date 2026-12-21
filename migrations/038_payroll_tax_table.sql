-- 038: the PAYE table a payroll run used is chosen by whoever runs payroll,
-- and recorded on the run and on every payslip.
--
-- The date still suggests the table (the scale in force at the end of the
-- period); tax_table_default keeps what the date would have picked, so a run
-- that used another table can be recognised later. A run whose choice differs
-- from the date's is marked needs_finance_confirmation, and cannot be approved
-- or posted until Finance (erp.post_payroll) confirms it -- somebody other
-- than the person who ran it.
--
-- A table's code is the year its scale takes effect ('2023', '2026'). Additive
-- and idempotent: nothing selects a table until a run asks for one.
ALTER TABLE erp_payroll_runs
    ADD COLUMN IF NOT EXISTS tax_table TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS tax_table_default TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS needs_finance_confirmation BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS tax_table_confirmed_by_employee_no TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS tax_table_confirmed_at TIMESTAMPTZ;

ALTER TABLE erp_payslips
    ADD COLUMN IF NOT EXISTS tax_table TEXT NOT NULL DEFAULT '';

-- Runs computed here before the choice existed used the date's table: say so.
UPDATE erp_payroll_runs r
   SET tax_table = t.code, tax_table_default = t.code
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
