package store

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// The run event carries every department's gross and employer NSSF, however
// small, plus the people with no department, and the parts add up to the run.
func TestPayrollRunDepartments(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	a := f.newEmployee("A", "")
	b := f.newEmployee("B", "")
	c := f.newEmployee("C", "")

	var runID string
	if err := pool.QueryRow(ctx, `INSERT INTO erp_payroll_runs (run_ref, period) VALUES ($1, '2031-01') RETURNING id::text`,
		f.prefix+"-RUN").Scan(&runID); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, `DELETE FROM erp_payroll_runs WHERE id = $1::uuid`, runID)
	for _, p := range []struct {
		id, no, dept   string
		gross, nssfEmp float64
	}{
		{a.ID.String(), a.EmployeeNo, "PROD", 1000000.50, 100000.05},
		{b.ID.String(), b.EmployeeNo, "PROD", 500000, 50000},
		{c.ID.String(), c.EmployeeNo, " ", 250000.25, 25000.02},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO erp_payslips (run_id, employee_id, employee_no, employee_name, department_code, gross, nssf_employer)
			VALUES ($1::uuid, $2::uuid, $3, 'T', $4, $5, $6)`, runID, p.id, p.no, p.dept, p.gross, p.nssfEmp); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	got, err := payrollRunDepartmentsTx(ctx, tx, uuid.MustParse(runID))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("departments %+v", got)
	}
	if got[0].Code != "PROD" || got[0].Gross != 1500000.50 || got[0].EmployerNSSF != 150000.05 || got[0].People != 2 {
		t.Fatalf("PROD %+v", got[0])
	}
	if got[1].Code != "" || got[1].Gross != 250000.25 || got[1].People != 1 {
		t.Fatalf("no department %+v", got[1])
	}
}
