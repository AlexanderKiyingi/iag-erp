package store

import (
	"context"
	"testing"
)

// The people directory is what maintenance claims technicians from: working
// people in any department, searchable, and never a leaver.
func TestSearchPeopleDirectory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	maint, prod := f.prefix+"MNT", f.prefix+"PRD"
	for _, code := range []string{maint, prod} {
		if _, err := f.store.pool.Exec(ctx, `INSERT INTO erp_departments (code, name) VALUES ($1, $1)`, code); err != nil {
			t.Fatal(err)
		}
	}
	tech := f.newEmployee("WELDER", maint)
	elec := f.newEmployee("ELECTRIC", prod)
	leaver := f.newEmployee("GONE", prod)
	if _, err := f.store.pool.Exec(ctx, `UPDATE erp_employees SET status = 'terminated' WHERE id = $1`, leaver.ID); err != nil {
		t.Fatal(err)
	}

	byNo := func(rows []DepartmentRosterRow) map[string]DepartmentRosterRow {
		out := map[string]DepartmentRosterRow{}
		for _, r := range rows {
			out[r.EmployeeNo] = r
		}
		return out
	}

	// Search by the fixture prefix: both departments, no leaver.
	rows, err := f.store.SearchPeopleDirectory(ctx, f.prefix, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	got := byNo(rows)
	if _, ok := got[tech.EmployeeNo]; !ok {
		t.Errorf("maintenance employee missing: %v", got)
	}
	if r, ok := got[elec.EmployeeNo]; !ok || r.DepartmentCode != prod {
		t.Errorf("production employee missing or wrong department: %+v", r)
	}
	if _, ok := got[leaver.EmployeeNo]; ok {
		t.Error("a terminated employee is offered")
	}

	// By name, case ignored.
	rows, err = f.store.SearchPeopleDirectory(ctx, "electric", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byNo(rows)[elec.EmployeeNo]; !ok {
		t.Errorf("name search missed %s", elec.EmployeeNo)
	}

	// Exact number lookup, and a leaver's number finds nobody.
	rows, err = f.store.SearchPeopleDirectory(ctx, "ignored", elec.EmployeeNo, 0)
	if err != nil || len(rows) != 1 || rows[0].EmployeeNo != elec.EmployeeNo {
		t.Fatalf("number lookup = %+v, err %v", rows, err)
	}
	rows, err = f.store.SearchPeopleDirectory(ctx, "", leaver.EmployeeNo, 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("leaver lookup = %+v, err %v; want none", rows, err)
	}

	// A % in the search is a literal, not a wildcard.
	rows, err = f.store.SearchPeopleDirectory(ctx, "%", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byNo(rows)[elec.EmployeeNo]; ok {
		t.Error("% matched everyone")
	}
}
