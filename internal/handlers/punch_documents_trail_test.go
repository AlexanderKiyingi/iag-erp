package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
)

// callWith is d.call with the permissions given here instead of the desk's.
func (d *desks) callWith(want int, who string, perms []string, method, path string, body any) map[string]any {
	d.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "test", "aud": []string{"iag.erp"}, "sub": d.sub(who).String(),
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "email": strings.ToLower(d.no(who)) + "@example.test",
		"principal_type": "user", "permissions": perms})
	token.Header["kid"] = "k"
	signed, err := token.SignedString(d.key)
	if err != nil {
		d.t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+signed)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	d.router.ServeHTTP(w, req)
	if w.Code != want {
		d.t.Fatalf("%s %s %s: got %d, want %d: %s", who, method, path, w.Code, want, w.Body)
	}
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func (d *desks) get(want int, who, path string) *httptest.ResponseRecorder {
	d.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "test", "aud": []string{"iag.erp"}, "sub": d.sub(who).String(),
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "email": strings.ToLower(d.no(who)) + "@example.test",
		"principal_type": "user", "permissions": deskRoles[who]})
	token.Header["kid"] = "k"
	signed, _ := token.SignedString(d.key)
	req := httptest.NewRequest("GET", "/api/v1"+path, nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	w := httptest.NewRecorder()
	d.router.ServeHTTP(w, req)
	if w.Code != want {
		d.t.Fatalf("%s GET %s: got %d, want %d: %s", who, path, w.Code, want, w.Body)
	}
	return w
}

var supervisor = []string{"erp.view_attendance", "erp.change_attendance"}

// The service checks where a punch was made, logs every attempt, and refuses
// one from outside the fences once CLOCK_GEOFENCE_ENFORCED is on.
func TestPunchLocationIsCheckedAndLogged(t *testing.T) {
	d := newDesks(t)
	staff := d.no("staff")
	site := d.prefix + " Plant"
	d.sql(`INSERT INTO erp_hr_module_records (module, status, data) VALUES ('sites', 'Active', $1)`,
		map[string]any{"name": site, "latitude": "0.4", "longitude": "32.5", "radiusMeters": "80"})
	d.sql(`UPDATE erp_employees SET attrs = attrs || jsonb_build_object('site', $1::text) WHERE employee_no = $2`, site, staff)

	inside := m{"latitude": "0.4", "longitude": "32.5", "accuracy_m": "10"}
	outside := m{"latitude": "1.0", "longitude": "32.5", "accuracy_m": "10"}

	check := d.call(http.StatusOK, "staff", "POST", "/me/punch-check", inside)
	if check["allowed"] != true || check["zone"] != site {
		t.Fatalf("punch-check inside: %v", check)
	}
	if out := d.call(http.StatusOK, "staff", "POST", "/me/punch-check", outside); out["verification"] != "Outside" {
		t.Fatalf("punch-check outside: %v", out)
	}

	// Switch off: kept, and its verdict logged.
	kept := d.call(http.StatusOK, "staff", "POST", "/me/clock-in", outside)
	if kept["verification"] != "Outside" || kept["employee_no"] != staff {
		t.Fatalf("clock-in with the switch off: %v", kept)
	}

	// Switch on: refused, and a member of staff cannot override their own.
	d.api.Cfg.ClockGeofenceEnforced = true
	refused := d.call(http.StatusForbidden, "staff", "POST", "/me/clock-out", outside)
	if refused["code"] != "outside_geofence" {
		t.Fatalf("refusal code %v", refused["code"])
	}
	withReason := m{"latitude": "1.0", "longitude": "32.5", "override_reason": "I am here"}
	if out := d.call(http.StatusForbidden, "staff", "POST", "/me/clock-out", withReason); out["code"] != "override_not_allowed" {
		t.Fatalf("self-override: %v", out)
	}
	if out := d.call(http.StatusOK, "staff", "POST", "/me/clock-out", inside); out["verification"] != "Verified" {
		t.Fatalf("clock-out inside: %v", out)
	}
	// No location at all is refused too.
	d.call(http.StatusForbidden, "staff", "POST", "/me/clock-in", nil)

	// A supervisor may override, and is named for it.
	over := d.callWith(http.StatusOK, "manager", supervisor, "POST", "/attendance/clock-in",
		m{"employee_no": staff, "latitude": "1.0", "longitude": "32.5", "override_reason": "GPS down at the gate"})
	if over["verification"] != "Outside" {
		t.Fatalf("override: %v", over)
	}

	// A punch the device refused (a failed fingerprint) is logged as such.
	dev := d.call(http.StatusCreated, "staff", "POST", "/me/punch-attempts",
		m{"kind": "in", "reason": "Biometric match failed", "latitude": "0.4", "longitude": "32.5"})
	if dev["decided_by"] != "device" || dev["accepted"] != false || dev["verification"] != "Verified" {
		t.Fatalf("device refusal: %v", dev)
	}

	// Staff cannot read the log; a supervisor can.
	d.call(http.StatusForbidden, "staff", "GET", "/attendance/punch-attempts", nil)
	all := d.callWith(http.StatusOK, "manager", supervisor, "GET", "/attendance/punch-attempts?employee_no="+staff, nil)
	rows, _ := all["items"].([]any)
	var accepted, rejected, overridden int
	for _, r := range rows {
		row := r.(map[string]any)
		if row["accepted"] == true {
			accepted++
		} else {
			rejected++
		}
		if row["override_reason"] == "GPS down at the gate" {
			overridden++
			if row["overridden_by"] != strings.ToLower(d.no("manager"))+"@example.test" {
				t.Fatalf("override not named: %v", row["overridden_by"])
			}
		}
	}
	// Kept: switch-off clock-in, inside clock-out, supervisor override.
	// Refused: outside clock-out, no-location clock-in, device refusal. The
	// self-override was turned away before anything was weighed.
	if accepted != 3 || rejected != 3 || overridden != 1 {
		t.Fatalf("punch log: %d kept, %d refused, %d overridden; want 3, 3, 1: %v", accepted, rejected, overridden, rows)
	}
	refusedOnly := d.callWith(http.StatusOK, "manager", supervisor, "GET", "/attendance/punch-attempts?refused=1&employee_no="+staff, nil)
	if n := len(refusedOnly["items"].([]any)); n != 3 {
		t.Fatalf("refused=1: %d rows, want 3", n)
	}

	// The day keeps where the punch was made.
	days := d.call(http.StatusOK, "staff", "GET", "/me/attendance", nil)
	dayRow := days["items"].([]any)[0].(map[string]any)
	if dayRow["latitude"] == nil || !strings.Contains(fmt.Sprint(dayRow["verification_note"]), "Override by") {
		t.Fatalf("attendance day lost the evidence: %v", dayRow)
	}

	// The log cannot be rewritten, even from the database login.
	if _, err := d.pool.Exec(d.ctx, `UPDATE erp_punch_attempts SET accepted = true WHERE employee_no = $1`, staff); err == nil {
		t.Fatal("punch attempts could be edited")
	}
}

// Staff see their own documents and HR's published ones, and nothing else.
func TestStaffSeeOnlyTheirOwnDocuments(t *testing.T) {
	d := newDesks(t)
	upload := func(record, name string) string {
		out := d.call(http.StatusCreated, "hr", "POST", "/attachments", m{
			"module": "payroll", "entity": "employees", "recordId": record,
			"files": []m{{"name": name, "dataUrl": receipt}},
		})
		return out["data"].([]any)[0].(map[string]any)["id"].(string)
	}
	mine := upload(d.no("staff"), d.prefix+"-contract.txt")
	theirs := upload(d.no("other"), d.prefix+"-other-contract.txt")
	handbook := upload("", d.prefix+"-handbook.txt")
	t.Cleanup(func() {
		_, _ = d.pool.Exec(d.ctx, `DELETE FROM erp_attachments WHERE filename LIKE $1`, d.prefix+"%")
	})

	d.call(http.StatusForbidden, "staff", "PATCH", "/attachments/"+handbook, m{"published_to_staff": true})
	pub := d.call(http.StatusOK, "hr", "PATCH", "/attachments/"+handbook, m{"published_to_staff": true})
	if pub["published_to_staff"] != true {
		t.Fatalf("publish: %v", pub)
	}

	d.call(http.StatusForbidden, "staff", "GET", "/attachments", nil)
	list := d.call(http.StatusOK, "staff", "GET", "/me/documents", nil)
	seen := map[string]bool{}
	for _, r := range list["items"].([]any) {
		seen[r.(map[string]any)["id"].(string)] = true
	}
	if !seen[mine] || !seen[handbook] || seen[theirs] {
		t.Fatalf("me/documents: mine %v, handbook %v, theirs %v", seen[mine], seen[handbook], seen[theirs])
	}
	if w := d.get(http.StatusOK, "staff", "/me/documents/"+mine); !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("download not served as an attachment: %v", w.Header())
	}
	d.get(http.StatusNotFound, "staff", "/me/documents/"+theirs)
	d.get(http.StatusNotFound, "staff", "/me/documents/"+uuid.NewString())

	// Withdrawn, it leaves everybody's list.
	d.call(http.StatusOK, "hr", "PATCH", "/attachments/"+handbook, m{"published_to_staff": false})
	d.get(http.StatusNotFound, "other", "/me/documents/"+handbook)
}

// Every change that succeeds is on the trail, named by what it is, for staff
// and HR alike; a refused one leaves nothing.
func TestChangeTrailIsWrittenByTheService(t *testing.T) {
	d := newDesks(t)
	staffEmail := strings.ToLower(d.no("staff")) + "@example.test"
	count := func() int {
		var n int
		if err := d.pool.QueryRow(d.ctx, `SELECT COUNT(*) FROM erp_change_trail WHERE user_email = $1`, staffEmail).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	before := count()
	d.call(http.StatusForbidden, "staff", "POST", "/leave-requests", m{})
	d.call(http.StatusOK, "staff", "POST", "/me/punch-check", m{})
	if count() != before {
		t.Fatal("a refused change or a read-only POST was put on the trail")
	}

	leaveDay := time.Now().AddDate(0, 0, 45)
	for leaveDay.Weekday() == time.Saturday || leaveDay.Weekday() == time.Sunday {
		leaveDay = leaveDay.AddDate(0, 0, 1)
	}
	iso := leaveDay.Format("2006-01-02")
	filed := d.call(http.StatusCreated, "staff", "POST", "/me/leave-requests", m{
		"leave_type_code": "ANNUAL", "starts_on": iso, "ends_on": iso, "days": 1, "reason": "trail test"})
	d.call(http.StatusOK, "staff", "POST", "/me/leave-requests/"+fmt.Sprint(filed["id"])+"/cancel", nil)
	if count() != before+2 {
		t.Fatalf("trail rows for staff: %d, want %d", count(), before+2)
	}

	d.call(http.StatusForbidden, "staff", "GET", "/audit-trail", nil)
	trail := d.call(http.StatusOK, "hr", "GET", "/audit-trail?q="+d.no("staff"), nil)
	var actions []string
	for _, r := range trail["items"].([]any) {
		row := r.(map[string]any)
		if row["user_email"] != staffEmail {
			continue
		}
		actions = append(actions, fmt.Sprint(row["action"]))
		if row["area"] != "Leave requests (own)" {
			t.Fatalf("area %v", row["area"])
		}
		if _, err := uuid.Parse(fmt.Sprint(row["record_label"])); err == nil {
			t.Fatalf("trail names a record by its id: %v", row["record_label"])
		}
		if row["employee_no"] != d.no("staff") {
			t.Fatalf("trail employee_no %v", row["employee_no"])
		}
	}
	if strings.Join(actions, ",") != "Cancel,Created" {
		t.Fatalf("trail actions %v, want Cancel,Created", actions)
	}
	// An error report the app keeps in the module store is not a change; a
	// folder is, and is named as one.
	hrEmail := strings.ToLower(d.no("hr")) + "@example.test"
	d.call(http.StatusCreated, "hr", "POST", "/hr/documents", m{"_entity": "audit-log", "title": "Not saved"})
	d.call(http.StatusCreated, "hr", "POST", "/hr/documents", m{"_entity": "history", "action": "Created"})
	d.call(http.StatusCreated, "hr", "POST", "/hr/documents", m{"_entity": "folders", "name": d.prefix + " Policies"})
	var areas []string
	rows, err := d.pool.Query(d.ctx, `SELECT area || ': ' || record_label FROM erp_change_trail WHERE user_email = $1 ORDER BY id`, hrEmail)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		areas = append(areas, a)
	}
	rows.Close()
	if strings.Join(areas, ",") != "Folders: "+d.prefix+" Policies" {
		t.Fatalf("module-store trail rows %v, want only the folder", areas)
	}

	if _, err := d.pool.Exec(d.ctx, `DELETE FROM erp_change_trail WHERE user_email = $1`, staffEmail); err == nil {
		t.Fatal("trail rows could be deleted")
	}
}

func TestTrailWording(t *testing.T) {
	cases := []struct{ method, route, action string }{
		{"POST", "/api/v1/leave-requests", "Created"},
		{"POST", "/api/v1/leave-requests/:id/approve", "Approve"},
		{"PATCH", "/api/v1/employees/:employee_no", "Updated"},
		{"DELETE", "/api/v1/attachments/:id", "Deleted"},
		{"POST", "/api/v1/me/clock-in", "Clock in"},
		{"POST", "/api/v1/hr/:module/import", "Imported"},
	}
	for _, c := range cases {
		if got := trailAction(c.method, c.route); got != c.action {
			t.Errorf("%s %s: %q, want %q", c.method, c.route, got, c.action)
		}
	}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Params = gin.Params{{Key: "id", Value: uuid.NewString()}, {Key: "action", Value: "withdraw"}}
	if got := trailAction("POST", routeWithVerb(c, "/api/v1/staff-requests/:id/:action")); got != "Withdraw" {
		t.Errorf("verb from the route parameter: %q", got)
	}
	if got := routeWithVerb(c, "/api/v1/attachments/:id"); got != "/api/v1/attachments/:id" {
		t.Errorf("an id parameter was put in the route: %q", got)
	}
	if got := labelOf(map[string]any{"id": uuid.NewString(), "employee_no": "E1", "first_name": "Ada", "last_name": "Obi"}); got != "Ada Obi (E1)" {
		t.Errorf("person label %q", got)
	}
	if got := labelOf(map[string]any{"reference": uuid.NewString()}); got != "" {
		t.Errorf("an id was used as a label: %q", got)
	}
	if got := trailLabel([]byte(`{"attendance":{"employee_no":"E2","employee_name":"Bo"},"verification":"Verified"}`)); got != "Bo (E2)" {
		t.Errorf("wrapped label %q", got)
	}
}

func TestPunchLocationRule(t *testing.T) {
	plant := store.GeofenceZone{Name: "Plant", Kind: "site", Site: "Plant", Centre: store.GeoPoint{Lat: 0.4, Lng: 32.5}, RadiusM: 80, Active: true}
	depot := store.GeofenceZone{Name: "Depot", Kind: "site", Site: "Depot", Centre: store.GeoPoint{Lat: 0.33, Lng: 32.6}, RadiusM: 60, Active: true}
	route := store.RouteCorridor{Name: "North run", WidthM: 250, Active: true,
		Waypoints: []store.GeoPoint{{Lat: 0.4, Lng: 32.5}, {Lat: 0.4, Lng: 32.52}}}
	zones := []store.GeofenceZone{plant, depot}

	if c := store.CheckPunchLocation(store.GeoPoint{Lat: 0.4, Lng: 32.5}, 0, zones, nil, "", ""); c.Status != "Verified" || c.Zone != "Plant" {
		t.Fatalf("at the plant: %+v", c)
	}
	// 111 m north of an 80 m fence: flagged (within 1.5x), accuracy allowance capped at 50 m.
	if c := store.CheckPunchLocation(store.GeoPoint{Lat: 0.401, Lng: 32.5}, 0, zones, nil, "", ""); c.Status != "Flagged" {
		t.Fatalf("just outside: %+v", c)
	}
	if c := store.CheckPunchLocation(store.GeoPoint{Lat: 0.401, Lng: 32.5}, 500, zones, nil, "", ""); c.Status != "Verified" {
		t.Fatalf("with a poor fix: %+v", c)
	}
	// A person assigned to the depot is not verified at the plant.
	if c := store.CheckPunchLocation(store.GeoPoint{Lat: 0.4, Lng: 32.5}, 0, zones, nil, "Depot", ""); c.Allowed() {
		t.Fatalf("at the wrong site: %+v", c)
	}
	// A site with no fence refuses rather than falling back to any site.
	if c := store.CheckPunchLocation(store.GeoPoint{Lat: 0.4, Lng: 32.5}, 0, zones, nil, "Nowhere", ""); c.Allowed() {
		t.Fatalf("unknown site: %+v", c)
	}
	// Field staff pass along their corridor, away from any site.
	if c := store.CheckPunchLocation(store.GeoPoint{Lat: 0.4, Lng: 32.51}, 0, []store.GeofenceZone{depot}, []store.RouteCorridor{route}, "", "north run"); c.Status != "Verified" || c.ZoneKind != "route" {
		t.Fatalf("on the corridor: %+v", c)
	}
	// An inactive fence counts for nothing.
	plant.Active = false
	if c := store.CheckPunchLocation(store.GeoPoint{Lat: 0.4, Lng: 32.5}, 0, []store.GeofenceZone{plant}, nil, "", ""); c.Allowed() {
		t.Fatalf("inactive fence: %+v", c)
	}
}
