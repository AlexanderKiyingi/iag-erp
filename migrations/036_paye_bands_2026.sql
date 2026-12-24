-- Uganda PAYE from 1 July 2026: the monthly resident bands that replace the
-- 2023 scale seeded by migration 010.
--
--   0 to 335,000            nil
--   335,000 to 410,000      20%
--   410,000 to 485,000      25%
--   485,000 to 10,000,000   30%
--   above 10,000,000        30% plus the additional 10%, so 40%
--
-- Source: PwC Worldwide Tax Summaries (Uganda, reviewed 2026-10-22), matched by
-- a second published summary. Finance must check these figures against URA's
-- own table before PAYROLL_ENABLED is switched on.
--
-- The 2023 rows stay: a pay period before 1 July 2026 still uses them, and a
-- payslip computed under them still explains itself. Pay runs pick the newest
-- set whose effective_from is on or before the period (store/payroll_calc.go).
-- base_tax is the cumulative tax at each band's lower bound, as in 010.
INSERT INTO erp_tax_bands (scheme, effective_from, seq, lower_bound, upper_bound, rate, base_tax)
SELECT 'UG_PAYE_MONTHLY', '2026-07-01'::date, v.seq, v.lo, v.hi, v.rate, v.base
FROM (VALUES
    (1,        0.00,     335000.00, 0.0000,       0.00),
    (2,   335000.00,     410000.00, 0.2000,       0.00),
    (3,   410000.00,     485000.00, 0.2500,   15000.00),
    (4,   485000.00,   10000000.00, 0.3000,   33750.00),
    (5, 10000000.00,           NULL, 0.4000, 2888250.00)
) AS v(seq, lo, hi, rate, base)
WHERE NOT EXISTS (
    SELECT 1 FROM erp_tax_bands b
    WHERE b.scheme = 'UG_PAYE_MONTHLY' AND b.effective_from = '2026-07-01'::date AND b.seq = v.seq
);
