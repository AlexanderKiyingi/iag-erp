package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The carry-over rule, on fixed dates.
func TestCarryOverRule(t *testing.T) {
	hire := day(2020, time.January, 1)
	alice := carryPerson{id: uuid.New(), no: "A", deptCode: "OPS", employment: "permanent", hire: &hire}
	casual := carryPerson{id: uuid.New(), no: "C", deptCode: "OPS", employment: "casual", hire: &hire}
	late := day(2026, time.July, 1)
	joiner := carryPerson{id: uuid.New(), no: "J", deptCode: "OPS", employment: "permanent", hire: &late}
	book := func(policies ...carryPolicy) *carryBook {
		return &carryBook{typeID: uuid.New(), typeCode: "ANNUAL", typeName: "Annual leave", daysPerYear: 21, paid: true,
			policies: policies, people: []carryPerson{alice, casual, joiner},
			requests: map[uuid.UUID][]carryRequest{
				// 2026: 15 taken of 21, so 6 unused.
				alice.id: {{day(2026, time.March, 2), 10}, {day(2026, time.August, 3), 5},
					// 2027: 2 days in February, 3 in May.
					{day(2027, time.February, 1), 2}, {day(2027, time.May, 3), 3}},
			},
			adjustments: map[uuid.UUID]map[int]carryAdjustment{}}
	}
	capped := carryPolicy{id: uuid.New(), name: "Staff", leaveType: "Annual",
		rule: carryRule{policy: "Staff", carry: "capped", cap: 5, expiry: 3}}
	uncapped := carryPolicy{id: uuid.New(), name: "Ops permanent", leaveType: "Annual", department: "ops", employmentType: "Permanent",
		rule: carryRule{policy: "Ops permanent", carry: "uncapped"}}
	none := carryPolicy{id: uuid.New(), name: "Casuals", employmentType: "casual", rule: carryRule{policy: "Casuals", carry: "none"}}

	t.Run("no policy carries nothing", func(t *testing.T) {
		got := book().carried(alice, 2027, day(2027, time.January, 5), carryDepth)
		if got.Days != 0 || got.Source != "none" {
			t.Fatalf("carried %+v, want nothing", got)
		}
	})
	t.Run("the cap limits what carries, and untaken days lapse at the expiry", func(t *testing.T) {
		b := book(capped)
		got := b.carried(alice, 2027, day(2027, time.January, 5), carryDepth)
		if got.Days != 5 || got.Usable != 5 || got.ExpiresOn == nil || *got.ExpiresOn != "2027-03-31" {
			t.Fatalf("in January %+v, want 5 usable until 2027-03-31", got)
		}
		// Two days taken by the end of March; the other three lapsed.
		got = b.carried(alice, 2027, day(2027, time.April, 1), carryDepth)
		if got.Usable != 2 || got.Lapsed != 3 {
			t.Fatalf("in April %+v, want 2 usable and 3 lapsed", got)
		}
	})
	t.Run("the most specific policy wins", func(t *testing.T) {
		b := book(capped, uncapped, none)
		if got := b.carried(alice, 2027, day(2027, time.June, 1), carryDepth); got.Policy != "Ops permanent" || got.Days != 48 || got.Usable != 48 {
			t.Fatalf("alice %+v, want 48 under Ops permanent (uncapped, never lapsing)", got)
		}
		if got := b.carried(casual, 2027, day(2027, time.June, 1), carryDepth); got.Policy != "Casuals" || got.Days != 0 {
			t.Fatalf("casual %+v, want nothing under Casuals", got)
		}
	})
	t.Run("a policy named on the record comes first", func(t *testing.T) {
		named := alice
		named.named = "staff"
		b := book(capped, uncapped)
		if got := b.carried(named, 2027, day(2027, time.January, 5), carryDepth); got.Policy != "Staff" || got.Days != 5 {
			t.Fatalf("%+v, want Staff's 5", got)
		}
	})
	t.Run("a mid-year joiner carries what they earned, less what they took", func(t *testing.T) {
		got := book(uncapped).carried(joiner, 2027, day(2027, time.January, 5), carryDepth)
		if got.Days != 10.5 {
			t.Fatalf("%+v, want 10.5 (six months of 21)", got)
		}
	})
	t.Run("someone hired this year carries nothing into it", func(t *testing.T) {
		if got := book(uncapped).carried(joiner, 2026, day(2026, time.December, 1), carryDepth); got.Days != 0 {
			t.Fatalf("%+v, want 0", got)
		}
	})
	t.Run("HR's figure replaces the policy's, and still lapses", func(t *testing.T) {
		b := book(capped)
		b.adjustments[alice.id] = map[int]carryAdjustment{2027: {days: 8, reason: "Agreed in the exit of the old system", by: "HR1"}}
		got := b.carried(alice, 2027, day(2027, time.April, 1), carryDepth)
		if got.Source != "adjusted" || got.Days != 8 || got.Usable != 2 || got.Lapsed != 6 || got.Reason == "" {
			t.Fatalf("%+v, want HR's 8, 2 used by March, 6 lapsed", got)
		}
	})
	t.Run("carried days follow on into the next year", func(t *testing.T) {
		b := book(uncapped)
		// Nothing taken in 2024 or 2025: 21 into 2025, 42 into 2026; 2026 added
		// 21 more and 15 were taken, so 48 into 2027. Followed carryDepth years back.
		if got := b.carried(alice, 2027, day(2027, time.January, 5), carryDepth); got.Days != 48 {
			t.Fatalf("%+v, want 48", got)
		}
	})
	t.Run("unpaid leave carries nothing", func(t *testing.T) {
		b := book(uncapped)
		b.paid = false
		if got := b.carried(alice, 2027, day(2027, time.January, 5), carryDepth); got.Days != 0 {
			t.Fatalf("%+v, want 0", got)
		}
	})
}

// Through the database: a policy HR saves changes what the request check
// allows, and HR's own figure, with a reason, replaces it.
func TestLeaveCarryThroughTheService(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM erp_leave_carry_adjustments WHERE employee_id IN
			(SELECT id FROM erp_employees WHERE employee_no LIKE $1)`, f.prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM erp_leave_policies WHERE name LIKE $1`, f.prefix+"%")
	})
	year := time.Now().UTC().Year()
	emp := f.newEmployee("CARRY", "")
	other := f.newEmployee("OTHER", "")
	var annual uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM erp_leave_types WHERE code = 'ANNUAL'`).Scan(&annual); err != nil {
		t.Fatal(err)
	}
	// Last year: 4 days taken of the annual entitlement.
	if _, err := pool.Exec(ctx, `INSERT INTO erp_leave_requests (employee_id, leave_type_id, starts_on, ends_on, days, status)
		VALUES ($1, $2, make_date($3, 6, 1), make_date($3, 6, 4), 4, 'approved')`, emp.ID, annual, year-1); err != nil {
		t.Fatal(err)
	}

	balance := func(no string) *LeaveBalance {
		t.Helper()
		b, err := f.store.GetLeaveBalance(ctx, no, "ANNUAL", year)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if b := balance(emp.EmployeeNo); b.OpeningDays != 0 {
		t.Fatalf("before any policy opening = %v, want 0", b.OpeningDays)
	}

	// Refused in words.
	if _, err := f.store.SaveLeavePolicy(ctx, nil, LeavePolicyInput{Name: f.prefix + " bad", CarryForward: "Capped"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a capped policy with no cap: %v, want a refusal", err)
	}
	pol, err := f.store.SaveLeavePolicy(ctx, nil, LeavePolicyInput{Name: f.prefix + " staff", LeaveType: "Annual",
		Department: f.prefix, CarryForward: "Capped", CarryForwardCap: "7", CarryForwardExpiryMonths: "12"})
	if err != nil {
		t.Fatal(err)
	}
	// The policy is for a department nobody is in; naming it on the record applies it.
	if _, err := pool.Exec(ctx, `UPDATE erp_employees SET attrs = attrs || jsonb_build_object('leavePolicy', $2::text) WHERE id = $1`,
		emp.ID, f.prefix+" staff"); err != nil {
		t.Fatal(err)
	}
	b := balance(emp.EmployeeNo)
	if b.OpeningDays != 7 || b.CarriedDays != 7 || b.CarriedExpiresOn == nil {
		t.Fatalf("with the policy %+v, want 7 carried (cap) with an expiry", b)
	}
	if b.RemainingDays != b.EntitledDays+7 {
		t.Fatalf("remaining %v, want entitlement + 7", b.RemainingDays)
	}
	if o := balance(other.EmployeeNo); o.OpeningDays != 0 {
		t.Fatalf("someone the policy does not cover carried %v", o.OpeningDays)
	}

	// HR's figure, with a reason.
	if _, err := f.store.SetLeaveCarry(ctx, emp.EmployeeNo, year, 3, " ", "HR"); !errors.Is(err, ErrConflict) {
		t.Fatalf("no reason: %v, want a refusal", err)
	}
	c, err := f.store.SetLeaveCarry(ctx, emp.EmployeeNo, year, 3, "Agreed at the year-end review", "HR")
	if err != nil {
		t.Fatal(err)
	}
	if c.Source != "adjusted" || c.Days != 3 || balance(emp.EmployeeNo).OpeningDays != 3 {
		t.Fatalf("after HR set 3: %+v", c)
	}
	var stored float64
	if err := pool.QueryRow(ctx, `SELECT opening_days FROM erp_leave_balances WHERE employee_id = $1 AND accrual_year = $2`,
		emp.ID, year).Scan(&stored); err != nil || stored != 3 {
		t.Fatalf("stored balance opening %v (%v), want 3", stored, err)
	}
	if c, err = f.store.ClearLeaveCarry(ctx, emp.EmployeeNo, year); err != nil || c.Days != 7 || c.Source != "policy" {
		t.Fatalf("cleared: %+v %v, want the policy's 7", c, err)
	}

	list, err := f.store.ListLeaveCarry(ctx, year, []string{emp.EmployeeNo, other.EmployeeNo})
	if err != nil || len(list) != 2 || list[0].EmployeeNo != emp.EmployeeNo || list[0].Days != 7 {
		t.Fatalf("list %+v %v", list, err)
	}
	people := []Employee{*emp}
	if err := f.store.WithAnnualCarry(ctx, people); err != nil || people[0].LeaveCarry == nil || people[0].LeaveCarry.Days != 7 {
		t.Fatalf("employee record carry %+v %v", people[0].LeaveCarry, err)
	}

	// Taking the policy off stops it applying.
	if err := f.store.DeactivateLeavePolicy(ctx, policyID(t, pol)); err != nil {
		t.Fatal(err)
	}
	if b := balance(emp.EmployeeNo); b.OpeningDays != 0 {
		t.Fatalf("after the policy was taken off opening = %v, want 0", b.OpeningDays)
	}
}

func policyID(t *testing.T, raw json.RawMessage) uuid.UUID {
	t.Helper()
	var row struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	return row.ID
}
