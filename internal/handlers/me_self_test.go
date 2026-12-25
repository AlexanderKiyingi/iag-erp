package handlers

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// An ordinary member of staff — no HR permission at all — reaches their own
// record, leave, days and payslips through /me, and only their own.
func TestMeSelfServiceForStaffWithoutHRPermissions(t *testing.T) {
	d := newDesks(t)
	staff := d.no("staff")

	// Without a permission the HR routes stay shut.
	d.call(http.StatusForbidden, "staff", "GET", "/leave-requests", nil)
	d.call(http.StatusForbidden, "staff", "POST", "/attendance/clock-in", map[string]any{"employee_no": staff})

	me := d.call(http.StatusOK, "staff", "GET", "/me/employee", nil)
	if me["employee_no"] != staff {
		t.Fatalf("me/employee: got %v, want %s", me["employee_no"], staff)
	}

	types := d.call(http.StatusOK, "staff", "GET", "/me/leave-types", nil)
	if items, _ := types["items"].([]any); len(items) == 0 {
		t.Fatal("me/leave-types: no leave types")
	}

	// Filing names the caller whatever the body says.
	day := time.Now().AddDate(0, 0, 40)
	for day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
		day = day.AddDate(0, 0, 1)
	}
	iso := day.Format("2006-01-02")
	mine := d.call(http.StatusCreated, "staff", "POST", "/me/leave-requests", map[string]any{
		"employee_no": d.no("manager"), "leave_type_code": "ANNUAL", "starts_on": iso, "ends_on": iso, "days": 1, "reason": "self-service test",
	})
	if mine["employee_no"] != staff {
		t.Fatalf("leave filed for %v, want the caller %s", mine["employee_no"], staff)
	}
	id := fmt.Sprint(mine["id"])

	list := d.call(http.StatusOK, "staff", "GET", "/me/leave-requests", nil)
	if find(d, list, "id", id) == nil {
		t.Fatal("me/leave-requests does not list the new request")
	}
	// Somebody else's list never shows it.
	other := d.call(http.StatusOK, "other", "GET", "/me/leave-requests", nil)
	otherRows, _ := other["items"].([]any)
	for _, row := range otherRows {
		if row.(map[string]any)["id"] == id {
			t.Fatal("another person's me/leave-requests lists the staff member's request")
		}
	}
	// Nor may they cancel it; it reads as not found.
	d.call(http.StatusNotFound, "other", "POST", "/me/leave-requests/"+id+"/cancel", nil)
	cancelled := d.call(http.StatusOK, "staff", "POST", "/me/leave-requests/"+id+"/cancel", nil)
	if cancelled["status"] != "cancelled" {
		t.Fatalf("cancel: status %v", cancelled["status"])
	}
	// A request that is no longer pending cannot be cancelled again.
	d.call(http.StatusNotFound, "staff", "POST", "/me/leave-requests/"+id+"/cancel", nil)

	d.call(http.StatusOK, "staff", "GET", "/me/leave-balance", nil)

	in := d.call(http.StatusOK, "staff", "POST", "/me/clock-in", map[string]any{"employee_no": d.no("manager")})
	if in["employee_no"] != staff {
		t.Fatalf("clock-in recorded for %v, want the caller %s", in["employee_no"], staff)
	}
	d.call(http.StatusOK, "staff", "POST", "/me/clock-out", nil)
	days := d.call(http.StatusOK, "staff", "GET", "/me/attendance", nil)
	if items, _ := days["items"].([]any); len(items) != 1 {
		t.Fatalf("me/attendance: %d days, want 1", len(items))
	}
	// The manager's own days are not the staff member's.
	if items, _ := d.call(http.StatusOK, "manager", "GET", "/me/attendance", nil)["items"].([]any); len(items) != 0 {
		t.Fatalf("manager's me/attendance has %d days, want 0", len(items))
	}

	d.call(http.StatusOK, "staff", "GET", "/me/payslips", nil)
}

// A sign-in with no staff record behind it gets the desk's own refusal.
func TestMeSelfServiceRefusesAnUnlinkedSignIn(t *testing.T) {
	d := newDesks(t)
	d.sql(`UPDATE erp_employees SET email = NULL WHERE employee_no = $1`, d.no("other"))
	for _, path := range []string{"/me/employee", "/me/leave-requests", "/me/attendance", "/me/payslips", "/me/leave-types"} {
		out := d.call(http.StatusForbidden, "other", "GET", path, nil)
		if out["code"] != "employee_link_required" {
			t.Fatalf("%s: code %v, want employee_link_required", path, out["code"])
		}
	}
	d.call(http.StatusForbidden, "other", "POST", "/me/clock-in", nil)
}
