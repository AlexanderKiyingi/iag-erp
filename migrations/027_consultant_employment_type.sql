-- Consultants are people HR records, so they are an employment type.
--
-- HR keeps every employee and consultant, and every other service picks its
-- people from HR's department roster. A consultant had no type to be filed
-- under: 'contract' means an employee on a fixed-term contract, who is paid
-- through payroll with PAYE and NSSF. A consultant is not: they invoice, and
-- Finance pays them with withholding tax. Filing them as 'contract' would put
-- them into every pay run.
--
-- The pay run leaves 'consultant' out on purpose (payrollEmployees), so a
-- consultant is neither paid by payroll nor listed as skipped on every run.
--
-- Additive, the same drop-and-re-add as 015: nothing that validated before
-- stops validating, and the running binary never writes the new value.

ALTER TABLE erp_employees DROP CONSTRAINT IF EXISTS erp_employees_employment_type_check;
ALTER TABLE erp_employees ADD CONSTRAINT erp_employees_employment_type_check
    CHECK (employment_type IN ('permanent', 'contract', 'casual', 'intern', 'consultant'));

ALTER TABLE erp_job_requisitions DROP CONSTRAINT IF EXISTS erp_job_requisitions_employment_type_check;
ALTER TABLE erp_job_requisitions ADD CONSTRAINT erp_job_requisitions_employment_type_check
    CHECK (employment_type IN ('permanent', 'contract', 'casual', 'intern', 'consultant'));
