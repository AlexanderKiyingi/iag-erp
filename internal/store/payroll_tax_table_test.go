package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The PAYE table is chosen by whoever runs payroll. Absent, the date picks it;
// a choice against the date has to be confirmed by Finance, and not by the
// person who ran payroll, before the run can be approved.
func TestPayrollTaxTableChoiceNeedsFinanceConfirmation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.store
	const period = "2024-03" // dates before 1 July 2026: the date picks "2023"

	runner := f.newEmployee("RUNNER", "")
	approver := f.newEmployee("APPR", "")
	finance := f.newEmployee("FIN", "")
	staff := f.newEmployee("STAFF", "")
	if _, err := s.SetCompensation(ctx, staff.EmployeeNo, 1_000_000, "UGX", 22, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.pool.Exec(context.Background(), `DELETE FROM erp_payroll_runs WHERE period = $1`, period)
	})

	tables, err := s.ListTaxTables(ctx, PayrollScheme, time.Date(2024, 3, 31, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) < 2 || tables[0].Code != "2026" || tables[1].Code != "2023" || tables[0].Default || !tables[1].Default {
		t.Fatalf("tables = %+v, want 2026 then 2023 with 2023 the March 2024 default", tables)
	}

	// No choice: today's behaviour, nothing to confirm.
	plain, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if plain.TaxTable != "2023" || plain.TaxTableDefault != "2023" || plain.NeedsFinanceConfirmation {
		t.Fatalf("default run = %q/%q needs=%v", plain.TaxTable, plain.TaxTableDefault, plain.NeedsFinanceConfirmation)
	}
	if _, err := s.ApprovePayrollRun(ctx, plain.ID, approver.EmployeeNo); err != nil {
		t.Fatalf("a run on the date's table approves as before: %v", err)
	}
	if _, err := s.CancelPayrollRun(ctx, plain.ID); err != nil {
		t.Fatal(err)
	}

	// Explicitly the same as the default is still not a different choice.
	same, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", "2023", nil)
	if err != nil || same.NeedsFinanceConfirmation {
		t.Fatalf("choosing the date's own table needs no confirmation: %v %+v", err, same)
	}

	// 2026 table on a 2024 period: against the date.
	run, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", "2026", nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.TaxTable != "2026" || run.TaxTableDefault != "2023" || !run.NeedsFinanceConfirmation {
		t.Fatalf("chosen run = %q/%q needs=%v", run.TaxTable, run.TaxTableDefault, run.NeedsFinanceConfirmation)
	}
	slips, err := s.ListPayslips(ctx, run.ID, []string{staff.EmployeeNo})
	if err != nil || len(slips) != 1 {
		t.Fatalf("payslips: %v %d", err, len(slips))
	}
	if slips[0].TaxTable != "2026" {
		t.Errorf("payslip table = %q, want 2026", slips[0].TaxTable)
	}
	// 1,000,000 under the 2026 scale: (410k-335k)*20% + (485k-410k)*25% + (1M-485k)*30% = 188,250.
	if slips[0].PAYE != 188250 {
		t.Errorf("PAYE = %.0f, want 188250 (2026 scale)", slips[0].PAYE)
	}

	// Not approvable until confirmed.
	if _, err := s.ApprovePayrollRun(ctx, run.ID, approver.EmployeeNo); !errors.Is(err, ErrTaxTableUnconfirmed) {
		t.Fatalf("approve before confirmation = %v, want ErrTaxTableUnconfirmed", err)
	}
	// The runner cannot confirm their own choice, even holding the Finance grant.
	if _, err := s.ConfirmPayrollTaxTable(ctx, run.ID, Desk{EmployeeNo: runner.EmployeeNo, Finance: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("runner confirming = %v, want refusal", err)
	}
	// Somebody without the Finance desk cannot.
	if _, err := s.ConfirmPayrollTaxTable(ctx, run.ID, Desk{EmployeeNo: approver.EmployeeNo}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-finance confirming = %v, want ErrForbidden", err)
	}
	got, err := s.ConfirmPayrollTaxTable(ctx, run.ID, Desk{EmployeeNo: finance.EmployeeNo, Finance: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.TaxTableConfirmedBy != finance.EmployeeNo || got.TaxTableConfirmedAt == nil {
		t.Fatalf("confirmation not recorded: %+v", got)
	}
	if _, err := s.ConfirmPayrollTaxTable(ctx, run.ID, Desk{EmployeeNo: finance.EmployeeNo, Finance: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("confirming twice = %v", err)
	}
	if _, err := s.PostPayrollRun(ctx, run.ID); !errors.Is(err, ErrRunNotApproved) {
		t.Fatalf("post before approval = %v", err)
	}
	if _, err := s.ApprovePayrollRun(ctx, run.ID, approver.EmployeeNo); err != nil {
		t.Fatalf("approve after confirmation: %v", err)
	}
	if _, err := s.PostPayrollRun(ctx, run.ID); err != nil {
		t.Fatalf("post after confirmation: %v", err)
	}

	// A table that does not exist is refused, not guessed.
	if _, err := s.CreatePayrollRun(ctx, "2024-04", "", runner.EmployeeNo, "", "1999", nil); !errors.Is(err, ErrUnknownTaxTable) {
		t.Fatalf("unknown table = %v", err)
	}
}

// Recomputing a run replaces the draft, so a confirmation cannot be carried
// over to figures it never saw.
func TestRecomputingDropsTheTableConfirmation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.store
	const period = "2024-05"
	runner := f.newEmployee("RUNNER", "")
	finance := f.newEmployee("FIN", "")
	t.Cleanup(func() {
		s.pool.Exec(context.Background(), `DELETE FROM erp_payroll_runs WHERE period = $1`, period)
	})
	run, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", "2026", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmPayrollTaxTable(ctx, run.ID, Desk{EmployeeNo: finance.EmployeeNo, Finance: true}); err != nil {
		t.Fatal(err)
	}
	again, err := s.CreatePayrollRun(ctx, period, "", runner.EmployeeNo, "", "2026", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !again.NeedsFinanceConfirmation || again.TaxTableConfirmedBy != "" {
		t.Fatalf("recomputed run kept a stale confirmation: %+v", again)
	}
}
