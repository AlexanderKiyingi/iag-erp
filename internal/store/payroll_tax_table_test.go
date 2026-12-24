package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The PAYE table is Finance's to define. Until Finance sends one the pay date
// picks it; once it does, runs take it and record where it came from. The last
// value stays, so payroll carries on if Finance cannot be reached.
func TestPayrollTaxTableFollowsFinance(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.store
	const period = "2024-03" // before 1 July 2026: the date picks "2023"

	runner := f.newEmployee("RUNNER", "")
	staff := f.newEmployee("STAFF", "")
	if _, err := s.SetCompensation(ctx, staff.EmployeeNo, 1_000_000, "UGX", 22, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	reset := func() {
		s.pool.Exec(context.Background(), `DELETE FROM erp_payroll_runs WHERE period = $1`, period)
		s.pool.Exec(context.Background(), `DELETE FROM erp_payroll_tax_table_setting`)
	}
	reset()
	t.Cleanup(reset)

	// Finance has not set one: the date rule, and the run says so.
	plain, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if plain.TaxTable != "2023" || plain.TaxTableDefault != "2023" || plain.TaxTableSource != "pay_date" || plain.TaxTableReadAt != nil {
		t.Fatalf("unset: %+v", plain)
	}

	// Finance sets 2026: the run takes it, against the date.
	if _, err := s.SetTaxTableSetting(ctx, PayrollTaxTableSetting{TaxTable: "2026", SetBy: "FIN-1"}); err != nil {
		t.Fatal(err)
	}
	run, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.TaxTable != "2026" || run.TaxTableDefault != "2023" || run.TaxTableSource != "finance" || run.TaxTableReadAt == nil {
		t.Fatalf("set: %+v", run)
	}
	slips, err := s.ListPayslips(ctx, run.ID, []string{staff.EmployeeNo})
	if err != nil || len(slips) != 1 {
		t.Fatalf("payslips: %v %d", err, len(slips))
	}
	if slips[0].TaxTable != "2026" {
		t.Errorf("payslip table = %q", slips[0].TaxTable)
	}
	// 1,000,000 under the 2026 scale: 188,250.
	if slips[0].PAYE != 188250 {
		t.Errorf("PAYE = %.0f, want 188250", slips[0].PAYE)
	}

	// Effective from a later date: an earlier period keeps the date rule.
	from := "2024-04-01"
	if _, err := s.SetTaxTableSetting(ctx, PayrollTaxTableSetting{TaxTable: "2026", EffectiveFrom: &from, SetBy: "FIN-1"}); err != nil {
		t.Fatal(err)
	}
	before, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if before.TaxTable != "2023" || before.TaxTableSource != "pay_date" {
		t.Fatalf("before effective date: %+v", before)
	}

	// Cleared: back to the date rule.
	if _, err := s.SetTaxTableSetting(ctx, PayrollTaxTableSetting{TaxTable: ""}); err != nil {
		t.Fatal(err)
	}
	cleared, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", nil)
	if err != nil || cleared.TaxTableSource != "pay_date" {
		t.Fatalf("cleared: %v %+v", err, cleared)
	}

	// A table that does not exist is refused, not stored.
	if _, err := s.SetTaxTableSetting(ctx, PayrollTaxTableSetting{TaxTable: "1999"}); !errors.Is(err, ErrUnknownTaxTable) {
		t.Fatalf("unknown table = %v", err)
	}
}
