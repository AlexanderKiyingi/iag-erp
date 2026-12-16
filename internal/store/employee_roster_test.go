package store

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The platform employee group is filled from this: everyone HR has working —
// consultants included, on leave and on probation included — and nobody
// suspended or gone.
func TestEmployeeRosterIdentities(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	lower := strings.ToLower(f.prefix)

	calls := 0
	f.store.SetRosterChangedHook(func() { calls++ })

	mk := func(suffix, empType, status, email string, userID *uuid.UUID) {
		t.Helper()
		e, err := f.store.CreateEmployee(ctx, CreateEmployeeInput{
			EmployeeNo: f.employeeNo(suffix), FirstName: "Test", LastName: suffix,
			EmploymentType: empType, HireDate: "2020-01-01", Email: email,
		})
		if err != nil {
			t.Fatalf("create %s: %v", suffix, err)
		}
		if _, err := f.store.pool.Exec(ctx,
			`UPDATE erp_employees SET status = $2, user_id = $3 WHERE id = $1`, e.ID, status, userID); err != nil {
			t.Fatal(err)
		}
	}
	linked := uuid.New()
	mk("STAFF", "permanent", "active", " "+f.prefix+"-Staff@Example.com ", nil)
	mk("CONS", "consultant", "active", lower+"-cons@example.com", nil)
	mk("LEAVE", "permanent", "on_leave", lower+"-leave@example.com", nil)
	mk("PROB", "intern", "probation", "", &linked)
	mk("SUSP", "permanent", "suspended", lower+"-susp@example.com", nil)
	mk("GONE", "permanent", "terminated", lower+"-gone@example.com", nil)
	mk("NOID", "casual", "active", "", nil)

	if calls != 7 {
		t.Errorf("roster hook ran %d times for 7 creates", calls)
	}

	r, err := f.store.EmployeeRosterIdentities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{lower + "-staff@example.com", lower + "-cons@example.com", lower + "-leave@example.com"} {
		if !slices.Contains(r.Emails, want) {
			t.Errorf("roster is missing %s", want)
		}
	}
	for _, gone := range []string{lower + "-susp@example.com", lower + "-gone@example.com"} {
		if slices.Contains(r.Emails, gone) {
			t.Errorf("roster includes %s", gone)
		}
	}
	if !slices.Contains(r.UserIDs, linked.String()) {
		t.Error("roster is missing the linked login")
	}
	if r.WithoutIdentity < 1 {
		t.Error("an employee with no email and no login should be counted as without identity")
	}
}
