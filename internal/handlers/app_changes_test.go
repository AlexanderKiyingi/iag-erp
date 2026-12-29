package handlers

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// asApp calls as a person using one of the other apps.
func (d *desks) asApp(want int, app, who string, perms []string, method, path string, body any) map[string]any {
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
	req.Header.Set("X-IAG-App", app)
	w := httptest.NewRecorder()
	d.router.ServeHTTP(w, req)
	if w.Code != want {
		d.t.Fatalf("%s %s %s %s: got %d, want %d: %s", app, who, method, path, w.Code, want, w.Body)
	}
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func TestOtherAppsKeepTheirChangeHistory(t *testing.T) {
	d := newDesks(t)
	fleet, pm := "iag-fleet-"+strings.ToLower(d.prefix), "iag-pm-"+strings.ToLower(d.prefix)
	admin := []string{"erp.admin.read"}
	id := uuid.NewString()
	labels := func(out map[string]any) string {
		var got []string
		for _, i := range out["items"].([]any) {
			got = append(got, i.(m)["record_label"].(string))
		}
		return strings.Join(got, ",")
	}

	d.asApp(201, fleet, "staff", nil, "POST", "/me/app-changes", m{"changes": []m{
		{"action": "Created", "module": "fleet", "entity": "vehicles", "label": "UBA 001A", "user_name": "somebody else"},
		{"action": "Updated", "module": "fleet", "entity": "drivers", "label": "Driver " + id, "details": "Changed: 100% phone"},
	}})
	d.asApp(201, fleet, "other", nil, "POST", "/me/app-changes", m{"changes": []m{{"action": "Deleted", "entity": "vehicles", "label": "UBA 002B"}}})
	d.asApp(201, pm, "staff", nil, "POST", "/me/app-changes", m{"changes": []m{{"action": "Created", "entity": "projects", "label": "Mill"}}})

	// An app's admin reads that app; everyone else reads their own changes there.
	all := d.asApp(200, fleet, "hr", admin, "GET", "/app-changes", nil)
	if got := labels(all); got != "UBA 002B,Driver …,UBA 001A" || all["scope"] != "all" {
		t.Fatalf("admin reads %q (%v)", got, all["scope"])
	}
	first := all["items"].([]any)[2].(m)
	if first["user_email"] != strings.ToLower(d.no("staff"))+"@example.test" || first["user_name"] == "somebody else" {
		t.Fatalf("who made it was taken from the request: %v", first)
	}
	own := d.asApp(200, fleet, "staff", nil, "GET", "/app-changes?user="+d.no("other"), nil)
	if labels(own) != "" || own["scope"] != "own" {
		t.Fatalf("staff read somebody else's changes: %v", own)
	}
	if got := labels(d.asApp(200, fleet, "staff", nil, "GET", "/app-changes", nil)); got != "Driver …,UBA 001A" {
		t.Fatalf("staff reads %q", got)
	}

	today := time.Now().UTC().Add(3 * time.Hour).Format("2006-01-02")
	for query, want := range map[string]string{
		"q=100%25":                        "Driver …",
		"q=1_0":                           "",
		"module=vehicles&action=creat":    "UBA 001A",
		"user=" + d.sub("other").String(): "UBA 002B",
		"from=" + today + "&to=" + today:  "UBA 002B,Driver …,UBA 001A",
		"to=2020-01-01":                   "",
		"limit=1":                         "UBA 002B",
	} {
		if got := labels(d.asApp(200, fleet, "hr", admin, "GET", "/app-changes?"+query, nil)); got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}

	d.asApp(400, "", "staff", nil, "POST", "/me/app-changes", m{"changes": []m{{"action": "Created"}}})
	d.asApp(400, "", "hr", admin, "GET", "/app-changes", nil)
	d.asApp(400, fleet, "staff", nil, "POST", "/me/app-changes", m{"changes": []m{}})
	d.asApp(400, fleet, "staff", nil, "POST", "/me/app-changes", m{"changes": []m{{"label": "no action"}}})
	d.asApp(400, fleet, "hr", admin, "GET", "/app-changes?from=yesterday", nil)

	// Rows cannot be rewritten, and none of this is a change to HR.
	if _, err := d.pool.Exec(d.ctx, `DELETE FROM erp_app_changes WHERE app = $1`, fleet); err == nil {
		t.Fatal("history could be deleted")
	}
	var n int
	if err := d.pool.QueryRow(d.ctx, `SELECT COUNT(*) FROM erp_change_trail WHERE route LIKE '%app-changes%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows on the HR trail (%v)", n, err)
	}
}

func TestClipHidesIDsAndCutsWholeCharacters(t *testing.T) {
	if got := clip(" Trip "+uuid.NewString()+" ", 50); got != "Trip …" {
		t.Fatalf("%q", got)
	}
	if got := clip("ééééé", 3); got != "éé…" {
		t.Fatalf("%q", got)
	}
	if _, ok := changeTime(time.Now().UTC().Format(time.RFC3339Nano), true); !ok {
		t.Fatal("a full time is refused")
	}
}
