package store

import (
	"context"
	"errors"
	"testing"
)

// The department roster is what other services pick people from: HR's people
// in one department, consultants included, leavers included (so a consumer
// can deactivate them), and nobody from another department.
func TestListDepartmentRoster(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	maint, prod := f.prefix+"MNT", f.prefix+"PRD"
	for _, code := range []string{maint, prod} {
		if _, err := f.store.pool.Exec(ctx, `INSERT INTO erp_departments (code, name) VALUES ($1, $1)`, code); err != nil {
			t.Fatal(err)
		}
	}
	f.newEmployee("TECH", maint)
	consultant, err := f.store.CreateEmployee(ctx, CreateEmployeeInput{
		EmployeeNo: f.employeeNo("CONS"), FirstName: "Test", LastName: "CONS",
		DepartmentCode: maint, EmploymentType: "contract", HireDate: "2020-01-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	leaver := f.newEmployee("GONE", maint)
	if _, err := f.store.pool.Exec(ctx, `UPDATE erp_employees SET status = 'terminated' WHERE id = $1`, leaver.ID); err != nil {
		t.Fatal(err)
	}
	f.newEmployee("OPER", prod)

	rows, err := f.store.ListDepartmentRoster(ctx, []string{" " + maint + " "}, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]DepartmentRosterRow{}
	for _, r := range rows {
		got[r.EmployeeNo] = r
	}
	if len(got) != 3 {
		t.Fatalf("roster = %v, want TECH, CONS and GONE", got)
	}
	if got[consultant.EmployeeNo].EmploymentType != "contract" || got[consultant.EmployeeNo].DepartmentCode != maint {
		t.Errorf("consultant row = %+v", got[consultant.EmployeeNo])
	}
	if got[leaver.EmployeeNo].Status != "terminated" {
		t.Errorf("leaver should be listed as terminated, got %+v", got[leaver.EmployeeNo])
	}
	if _, ok := got[f.employeeNo("OPER")]; ok {
		t.Error("production employee is on the maintenance roster")
	}

	both, err := f.store.ListDepartmentRoster(ctx, []string{maint, prod}, "", 0, 0)
	if err != nil || len(both) != 4 {
		t.Fatalf("two departments: %d rows, err %v; want 4", len(both), err)
	}
	if _, err := f.store.ListDepartmentRoster(ctx, []string{""}, "", 0, 0); !errors.Is(err, ErrBadInput) {
		t.Fatalf("no department: err = %v, want ErrBadInput", err)
	}
}
