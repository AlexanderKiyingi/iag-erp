package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-erp/backend/internal/config"
	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/migrate"
	"iag-erp/backend/internal/store"
)

// desks is a small company behind the real router, with real signed tokens:
// who may do what is the whole point of these endpoints.
type desks struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	st     *store.Store
	router http.Handler
	key    *rsa.PrivateKey
	prefix string
}

var deskRoles = map[string][]string{
	"hr":       {"erp.view_employee", "erp.change_employee", "erp.view_hr_records", "erp.change_hr_records", "erp.view_disciplinary", "erp.change_disciplinary", "erp.view_recruitment", "erp.change_recruitment", "erp.change_training"},
	"finance":  {"erp.post_payroll"},
	"director": {"erp.approve_payroll", "erp.view_recruitment", "erp.change_recruitment"},
	"manager":  nil,
	"staff":    nil,
	"other":    nil,
}

func newDesks(t *testing.T) *desks {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kid": "k", "kty": "RSA", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	}))
	verifier := authclient.NewVerifier(authclient.Options{JWKSURL: jwks.URL, Issuer: "test", Audience: "iag.erp"})
	if err := verifier.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	d := &desks{t: t, ctx: ctx, pool: pool, st: st, key: key, prefix: "D" + strings.ToUpper(uuid.NewString()[:8])}
	d.router = NewRouter(RouterDeps{API: &API{Cfg: &config.Config{ServiceName: "erp-test"}, Store: st}, StrictRBAC: true,
		PlatformAuth: appmw.NewPlatformAuth(appmw.PlatformAuthOptions{Mode: "jwt", Verifier: verifier})})
	for who := range deskRoles {
		hired := "2020-01-06"
		if _, err := st.CreateEmployee(ctx, store.CreateEmployeeInput{EmployeeNo: d.no(who), FirstName: who, LastName: "Test",
			Email: strings.ToLower(d.no(who)) + "@example.test", HireDate: hired}); err != nil {
			t.Fatal(err)
		}
	}
	d.sql(`UPDATE erp_employees SET manager_id = (SELECT id FROM erp_employees WHERE employee_no = $1) WHERE employee_no = $2`, d.no("manager"), d.no("staff"))
	d.sql(`UPDATE erp_employees SET manager_id = (SELECT id FROM erp_employees WHERE employee_no = $1) WHERE employee_no = $2`, d.no("director"), d.no("manager"))
	t.Cleanup(func() {
		jwks.Close()
		pool.Close()
	})
	return d
}

func (d *desks) no(who string) string { return d.prefix + strings.ToUpper(who) }

func (d *desks) sql(q string, args ...any) {
	d.t.Helper()
	if _, err := d.pool.Exec(d.ctx, q, args...); err != nil {
		d.t.Fatal(err)
	}
}

// call makes a request as somebody and expects a status.
func (d *desks) call(want int, who, method, path string, body any) map[string]any {
	d.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "test", "aud": []string{"iag.erp"}, "sub": uuid.NewString(),
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "email": strings.ToLower(d.no(who)) + "@example.test",
		"principal_type": "user", "permissions": deskRoles[who]})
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

func find(d *desks, list map[string]any, key string, value any) map[string]any {
	d.t.Helper()
	items, _ := list["items"].([]any)
	for _, i := range items {
		if m := i.(map[string]any); m[key] == value {
			return m
		}
	}
	d.t.Fatalf("no item with %s = %v in %v", key, value, list)
	return nil
}

type m = map[string]any

func day(offset int) string {
	return time.Now().UTC().Add(3*time.Hour).AddDate(0, 0, offset).Format("2006-01-02")
}

const receipt = "data:text/plain;base64,cmVjZWlwdA=="

func (d *desks) setRates() {
	s := d.call(200, "hr", "GET", "/hr-settings", nil)
	for _, z := range s["per_diem"].([]any) {
		z.(m)["staff"], z.(m)["managers"] = 100000, 150000
	}
	for _, a := range s["allowances"].([]any) {
		if a.(m)["basis"] == "rate" {
			a.(m)["rate"] = 1000
		}
	}
	s["director_above"], s["finance_loan_above"], s["night_allowance"] = 300000, 500000, 5000
	d.call(403, "staff", "PATCH", "/hr-settings", s)
	d.call(200, "hr", "PATCH", "/hr-settings", s)
}

func TestTripFromAskingToClosed(t *testing.T) {
	d := newDesks(t)
	trip := m{"kind": "trip", "title": "Gulu", "note": "Visit farmers", "starts_on": day(-4), "ends_on": day(-2),
		"trip": m{"zone": "Other districts", "transport": "Bus", "fares": 60000}}
	d.sql(`DELETE FROM erp_hr_settings`)
	d.call(409, "staff", "POST", "/staff-requests", trip) // no per diem set yet
	d.setRates()
	made := d.call(200, "staff", "POST", "/staff-requests", trip)
	// Two nights and a half at 100,000, and the bus.
	if made["amount"] != 310000.0 || made["stage"] != "manager" {
		t.Fatalf("trip = %v", made)
	}
	path := "/staff-requests/" + made["id"].(string)
	d.call(404, "other", "GET", path, nil)
	d.call(404, "other", "POST", path+"/decide", m{"approve": true})
	d.call(409, "staff", "POST", path+"/decide", m{"approve": true})
	if got := d.call(200, "manager", "POST", path+"/decide", m{"approve": true}); got["stage"] != "finance" {
		t.Fatalf("after the manager: %v", got["stage"])
	}
	if got := d.call(200, "finance", "POST", path+"/decide", m{"approve": true}); got["stage"] != "director" {
		t.Fatalf("above the limit it goes to the director, not %v", got["stage"])
	}
	if got := d.call(200, "director", "POST", path+"/decide", m{"approve": true}); got["stage"] != "to_pay" {
		t.Fatalf("after the director: %v", got["stage"])
	}
	d.call(403, "hr", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "mobile_money"})
	voucher := d.call(200, "finance", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "mobile_money"})
	if voucher["total"] != 310000.0 {
		t.Fatalf("voucher = %v", voucher)
	}
	d.call(409, "finance", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "mobile_money"})
	d.call(200, "staff", "POST", path+"/accounts", m{"spent": 50000, "returned": true, "report": "Met 12 farmers",
		"receipt": m{"name": "bus.txt", "data_url": receipt}})
	if got := d.call(200, "finance", "POST", path+"/decide", m{"approve": true}); got["stage"] != "closed" {
		t.Fatalf("after the accounts: %v", got["stage"])
	}
	events := d.call(200, "staff", "GET", path, nil)["events"].([]any)
	if len(events) < 6 {
		t.Errorf("history has %d steps", len(events))
	}
	if desk := d.call(200, "staff", "GET", "/me/desk", nil); len(desk["notices"].([]any)) == 0 {
		t.Error("nobody told the traveller")
	}
}

func TestClaimsLoansAndLetters(t *testing.T) {
	d := newDesks(t)
	d.setRates()
	d.sql(`INSERT INTO erp_employee_compensation (employee_id, monthly_gross, effective_from)
		SELECT id, 1040000, '2020-01-01' FROM erp_employees WHERE employee_no = $1`, d.no("staff"))
	overtime := m{"kind": "allowance", "title": "Overtime", "note": "Late truck", "starts_on": day(-1),
		"lines": []any{m{"employee_no": d.no("staff"), "quantity": 2}}}
	d.call(403, "other", "POST", "/staff-requests", overtime)
	made := d.call(200, "manager", "POST", "/staff-requests", overtime)
	if made["amount"] != nil {
		t.Errorf("a manager can work a salary out from %v", made["amount"])
	}
	d.call(409, "manager", "POST", "/staff-requests", overtime) // twice for one day
	mine := find(d, d.call(200, "staff", "GET", "/staff-requests?mine=true", nil), "request_no", made["request_no"])
	if a, _ := mine["amount"].(float64); a < 18000 { // 1,040,000 / 173.33 x 2 hours x 1.5, or x 2 on a rest day
		t.Errorf("overtime = %v", mine["amount"])
	}
	// The manager gets nothing from it, but asked for it themselves: their own
	// manager decides.
	d.call(409, "manager", "POST", "/staff-requests/"+made["id"].(string)+"/decide", m{"approve": true})
	d.call(200, "director", "POST", "/staff-requests/"+made["id"].(string)+"/decide", m{"approve": true})

	d.call(409, "staff", "POST", "/staff-requests", m{"kind": "expense", "title": "Fuel", "note": "Generator", "amount": 5000})
	exp := d.call(200, "staff", "POST", "/staff-requests", m{"kind": "expense", "title": "Fuel", "note": "Generator", "amount": 5000,
		"receipt": m{"name": "r.txt", "data_url": receipt}})
	d.call(200, "finance", "GET", "/staff-requests/"+exp["id"].(string)+"/receipt", nil)
	d.call(404, "other", "GET", "/staff-requests/"+exp["id"].(string)+"/receipt", nil)
	d.call(200, "staff", "POST", "/staff-requests/"+exp["id"].(string)+"/withdraw", m{})

	d.call(409, "staff", "POST", "/staff-requests", m{"kind": "advance", "note": "Fees", "amount": 900000})
	loan := d.call(200, "staff", "POST", "/staff-requests", m{"kind": "loan", "note": "Roof", "amount": 600000, "months": 6})
	path := "/staff-requests/" + loan["id"].(string) + "/decide"
	for _, step := range [][2]string{{"manager", "hr"}, {"hr", "finance"}, {"finance", "approved"}} {
		if got := d.call(200, step[0], "POST", path, m{"approve": true}); got["stage"] != step[1] {
			t.Fatalf("loan after %s: %v, want %s", step[0], got["stage"], step[1])
		}
	}
	var loans int
	if err := d.pool.QueryRow(d.ctx, `SELECT COUNT(*) FROM erp_hr_module_records WHERE module = 'payroll' AND data->>'_entity' = 'loans'
		AND data->>'status' = 'Approved' AND data::text LIKE '%' || $1 || '%'`, loan["request_no"]).Scan(&loans); err != nil || loans != 1 {
		t.Errorf("payroll sees %d loans (%v)", loans, err)
	}
	letter := d.call(200, "staff", "POST", "/staff-requests", m{"kind": "letter", "title": "Employment letter", "note": "Bank", "show_pay": true})
	d.call(409, "hr", "POST", "/staff-requests/"+letter["id"].(string)+"/decide", m{"approve": false}) // a no needs a reason
	if got := d.call(200, "hr", "POST", "/staff-requests/"+letter["id"].(string)+"/decide", m{"approve": true}); got["stage"] != "approved" {
		t.Errorf("letter = %v", got["stage"])
	}

	// HR filing for somebody else does not then approve it themselves.
	filed := d.call(200, "hr", "POST", "/staff-requests", m{"kind": "advance", "employee_no": d.no("staff"), "note": "Fees", "amount": 100000})
	d.call(200, "manager", "POST", "/staff-requests/"+filed["id"].(string)+"/decide", m{"approve": true})
	if got := d.call(200, "hr", "GET", "/staff-requests/"+filed["id"].(string), nil); got["stage"] != "hr" || got["can_decide"] != false {
		t.Errorf("HR who filed it may decide it: %v %v", got["stage"], got["can_decide"])
	}
	d.call(409, "hr", "POST", "/staff-requests/"+filed["id"].(string)+"/decide", m{"approve": true})

	// Paying overtime: Finance without the pay grant sees no amounts on the voucher.
	ot := "/staff-requests/" + made["id"].(string)
	for range 4 {
		stage := d.call(200, "hr", "GET", ot, nil)["stage"]
		who := map[any]string{"hr": "hr", "finance": "finance", "director": "director"}[stage]
		if who == "" {
			break
		}
		d.call(200, who, "POST", ot+"/decide", m{"approve": true})
	}
	paid := d.call(200, "finance", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "bank_transfer"})
	if paid["total"] != nil {
		t.Errorf("the voucher total gives overtime pay away: %v", paid["total"])
	}
	for _, l := range paid["lines"].([]any) {
		if l.(m)["amount"] != nil {
			t.Errorf("a voucher line gives overtime pay away: %v", l)
		}
	}
}

func TestRosterBelongsToWhoPlansIt(t *testing.T) {
	d := newDesks(t)
	now := time.Now().UTC()
	monday := now.AddDate(0, 0, 7-(int(now.Weekday())+6)%7).Format("2006-01-02")
	d.sql(`DELETE FROM erp_roster_weeks WHERE week_start >= $1::date`, monday)
	change := m{"changes": []any{m{"employee_no": d.no("staff"), "date": monday, "shift": "N"}}}
	d.call(403, "other", "POST", "/roster/days", change)
	d.call(200, "manager", "POST", "/roster/days", change)
	if len(d.call(200, "staff", "GET", "/me/desk?only=shifts", nil)["shifts"].([]any)) != 0 {
		t.Error("a draft roster was shown")
	}
	d.call(403, "manager", "POST", "/roster/publish", m{"week": monday})
	d.call(200, "hr", "POST", "/roster/publish", m{"week": monday})
	if len(d.call(200, "staff", "GET", "/me/desk?only=shifts", nil)["shifts"].([]any)) != 1 {
		t.Error("the published shift is missing")
	}
	d.call(400, "hr", "POST", "/roster/days", m{"changes": []any{m{"employee_no": d.no("staff"), "date": monday, "shift": "ZZ"}}})
	d.call(200, "hr", "POST", "/roster/copy", m{"week": time.Now().UTC().AddDate(0, 0, 14-(int(now.Weekday())+6)%7).Format("2006-01-02")})
}

func TestCasualWagesNeedTwoPeople(t *testing.T) {
	d := newDesks(t)
	name := "Casual " + d.prefix
	d.call(403, "staff", "GET", "/casuals", nil)
	w := d.call(200, "hr", "POST", "/casuals", m{"name": name, "job": "Loader", "site": "Kampala", "started_on": day(-30), "daily_rate": 20000, "phone": d.prefix})
	id := w["id"].(string)
	d.call(200, "hr", "POST", "/casual-sheet", m{"date": day(-1), "rows": []any{m{"casual_id": id, "worked": true}}})
	d.call(409, "hr", "POST", "/casual-sheet/approve", m{"date": day(-1)})
	// Somebody else from HR approves it.
	deskRoles["other"] = deskRoles["hr"]
	defer func() { deskRoles["other"] = nil }()
	d.call(200, "other", "POST", "/casual-sheet/approve", m{"date": day(-1)})
	find(d, d.call(200, "hr", "GET", "/casual-wages?up_to="+day(0), nil), "name", name)
	d.call(403, "hr", "POST", "/casual-wages/pay", m{"up_to": day(0), "method": "petty_cash"})
	d.call(400, "finance", "POST", "/casual-wages/pay", m{"up_to": day(0), "method": "gold"})
	paid := d.call(200, "finance", "POST", "/casual-wages/pay", m{"up_to": day(0), "method": "petty_cash"})
	if paid["total"].(float64) < 20000 {
		t.Errorf("paid %v", paid)
	}
	d.call(409, "finance", "POST", "/casual-wages/pay", m{"up_to": day(0), "method": "petty_cash"})
	d.call(200, "hr", "GET", "/casual-days?from="+day(-7)+"&to="+day(0), nil)
	d.call(200, "hr", "POST", "/casuals/"+id+"/end", m{"last_day": day(0), "reason": "Season over"})
}

func TestCaseNoticeSuspensionAndDismissal(t *testing.T) {
	d := newDesks(t)
	opened := d.call(201, "hr", "POST", "/disciplinary/cases", m{"employee_no": d.no("staff"), "category": "conduct", "severity": "gross",
		"description": "Missing stock"})
	id := opened["id"].(string)
	path := "/disciplinary/cases/" + id
	d.call(200, "hr", "POST", path+"/advance", m{"to": "under_investigation", "investigator_employee_no": d.no("manager")})

	d.call(403, "manager", "POST", path+"/suspend", m{"starts_on": day(0), "ends_on": day(5), "pay_percent": 50, "reason": "Inquiry"})
	d.call(409, "hr", "POST", path+"/suspend", m{"starts_on": day(0), "ends_on": day(28), "pay_percent": 50, "reason": "Inquiry"})
	d.call(200, "hr", "POST", path+"/suspend", m{"starts_on": day(0), "ends_on": day(27), "pay_percent": 50, "reason": "Inquiry"})
	d.call(409, "hr", "POST", path+"/suspend", m{"starts_on": day(0), "ends_on": day(5), "pay_percent": 50, "reason": "Inquiry"})
	// A suspension that ran out but was never ended says so, rather than "already suspended".
	d.sql(`UPDATE erp_suspensions SET starts_on = starts_on - 40, ends_on = ends_on - 40 WHERE case_id = $1`, id)
	if got := d.call(409, "hr", "POST", path+"/suspend", m{"starts_on": day(0), "ends_on": day(5), "pay_percent": 50, "reason": "Inquiry"}); !strings.Contains(fmt.Sprint(got["error"]), "ran out") {
		t.Errorf("an expired suspension should be named: %v", got)
	}
	d.sql(`UPDATE erp_suspensions SET starts_on = starts_on + 40, ends_on = ends_on + 40 WHERE case_id = $1`, id)
	if len(d.call(200, "staff", "GET", "/me/desk?only=suspensions", nil)["suspensions"].([]any)) != 1 {
		t.Error("the suspension is not on their page")
	}
	deskRoles["staff"] = []string{"erp.change_attendance"}
	defer func() { deskRoles["staff"] = nil }()
	d.call(409, "staff", "POST", "/attendance/clock-in", m{"employee_no": d.no("staff")})

	d.call(200, "hr", "POST", path+"/advance", m{"to": "hearing_scheduled", "hearing_on": day(10)})
	decide := m{"to": "decided", "outcome": "dismissal", "note": "Proven"}
	d.call(409, "hr", "POST", path+"/advance", decide) // nobody asked for their side
	d.call(200, "hr", "POST", path+"/notice", m{"text": "Stock is missing from your shift"})
	d.call(409, "hr", "POST", path+"/advance", decide) // still has time to reply
	mine := d.call(200, "staff", "GET", "/me/desk?only=cases", nil)["cases"].([]any)
	if len(mine) != 1 || strings.Contains(fmt.Sprint(mine), "Missing stock") {
		t.Errorf("their own cases = %v", mine)
	}
	d.call(404, "other", "POST", "/me/cases/"+id+"/reply", m{"text": "Not me"})
	d.call(200, "staff", "POST", "/me/cases/"+id+"/reply", m{"text": "I handed over at six"})
	d.call(409, "staff", "POST", "/me/cases/"+id+"/reply", m{"text": "Again"})
	d.call(200, "hr", "POST", path+"/advance", decide)

	propose := m{"ground": "Theft", "last_day": day(1)}
	d.call(409, "hr", "POST", path+"/dismissal", propose) // two months' notice after six years
	propose["summary"], propose["do_not_rehire"] = true, true
	d.call(200, "hr", "POST", path+"/dismissal", propose)
	waiting := find(d, d.call(200, "director", "GET", "/disciplinary/dismissals", nil), "case_id", id)
	decidePath := "/disciplinary/dismissals/" + waiting["id"].(string) + "/decide"
	d.call(403, "hr", "POST", decidePath, m{"approve": true})
	deskRoles["hr"] = append(deskRoles["hr"], "erp.approve_payroll")
	d.call(409, "hr", "POST", decidePath, m{"approve": true}) // they proposed it
	deskRoles["hr"] = deskRoles["hr"][:len(deskRoles["hr"])-1]
	d.call(200, "director", "POST", decidePath, m{"approve": true})
	if x := find(d, d.call(200, "hr", "GET", "/exits", nil), "employee_no", d.no("staff")); x["status"] != "planned" || x["do_not_rehire"] != true {
		t.Errorf("exit = %v", x)
	}
	d.call(409, "hr", "DELETE", "/employees/"+d.no("staff")+"/exit", nil) // an approved dismissal is not undone by hand
	// nor overwritten through the ordinary exit
	d.call(409, "hr", "POST", "/employees/"+d.no("staff")+"/exit", m{"last_day": day(60), "reason": "Resignation"})

	d.sql(`UPDATE erp_exits SET last_day = last_day - 5 WHERE employee_id = (SELECT id FROM erp_employees WHERE employee_no = $1)`, d.no("staff"))
	if err := d.st.ApplyExits(d.ctx); err != nil {
		t.Fatal(err)
	}
	if emp, err := d.st.GetEmployee(d.ctx, d.no("staff")); err != nil || emp.Status != "terminated" {
		t.Errorf("after the last day: %v %v", emp, err)
	}
	if s := find(d, d.call(200, "hr", "GET", "/disciplinary/suspensions", nil), "case_id", id); s["outcome"] != "dismissed" {
		t.Errorf("suspension = %v", s)
	}
}

func TestContractsAndExit(t *testing.T) {
	d := newDesks(t)
	d.sql(`UPDATE erp_employees SET status = 'probation', hire_date = $2, attrs = attrs || jsonb_build_object('probationEnd', $3::text) WHERE employee_no = $1`,
		d.no("staff"), day(-170), day(10))
	path := "/employees/" + d.no("staff")
	d.call(403, "manager", "POST", path+"/employment", m{"action": "confirm"})
	d.call(409, "hr", "POST", path+"/employment", m{"action": "extend_probation", "until": day(400), "note": "Needs time"})
	d.call(409, "hr", "POST", path+"/employment", m{"action": "extend_probation", "until": day(60)})
	d.call(200, "hr", "POST", path+"/employment", m{"action": "extend_probation", "until": day(60), "note": "Needs time"})
	d.call(200, "hr", "POST", path+"/employment", m{"action": "confirm"})
	d.call(409, "hr", "POST", path+"/employment", m{"action": "confirm"})
	d.call(200, "hr", "POST", path+"/employment", m{"action": "renew", "until": day(300)})
	if n := len(d.call(200, "hr", "GET", path+"/employment", nil)["items"].([]any)); n != 3 {
		t.Errorf("%d events", n)
	}

	// The manager leaves: their people move up.
	d.call(409, "hr", "POST", "/employees/"+d.no("manager")+"/exit", m{"last_day": day(-1), "reason": "Dismissal"})
	d.call(200, "hr", "POST", "/employees/"+d.no("manager")+"/exit", m{"last_day": day(-1), "reason": "Resignation"})
	var boss string
	if err := d.pool.QueryRow(d.ctx, `SELECT m.employee_no FROM erp_employees e JOIN erp_employees m ON m.id = e.manager_id WHERE e.employee_no = $1`, d.no("staff")).Scan(&boss); err != nil || boss != d.no("director") {
		t.Errorf("staff now report to %s (%v)", boss, err)
	}
	d.call(409, "hr", "POST", "/employees/"+d.no("hr")+"/exit", m{"last_day": day(3), "reason": "Resignation"}) // not one's own
	d.call(200, "hr", "POST", path+"/exit", m{"last_day": day(3), "reason": "Resignation"})
	d.call(200, "hr", "DELETE", path+"/exit", nil)
}

func TestWorkplaceHiringAndMyPage(t *testing.T) {
	d := newDesks(t)
	made := d.call(200, "staff", "POST", "/me/incidents", m{"kind": "near_miss", "severity": "low", "site": "Store", "happened_on": day(0), "description": "Wet floor"})
	d.call(403, "staff", "GET", "/safety/incidents", nil)
	d.call(409, "hr", "POST", "/safety/incidents/"+made["id"].(string)+"/close", m{"fix": ""})
	d.call(200, "hr", "POST", "/safety/incidents/"+made["id"].(string)+"/close", m{"fix": "Mat added", "days_lost": 0})
	d.call(200, "hr", "POST", "/safety/medicals", m{"employee_no": d.no("staff"), "checked_on": day(-1), "outcome": "fit", "next_due_on": day(364)})
	find(d, d.call(200, "hr", "GET", "/safety/medicals", nil), "employee_no", d.no("staff"))

	item := d.call(200, "hr", "POST", "/staff-items", m{"tag": d.prefix, "name": "Laptop", "kind": "device", "condition": "good"})
	d.call(409, "hr", "POST", "/staff-items", m{"tag": strings.ToLower(d.prefix), "name": "Laptop", "kind": "device", "condition": "good"})
	p := "/staff-items/" + item["id"].(string)
	d.call(200, "hr", "POST", p+"/issue", m{"employee_no": d.no("staff")})
	d.call(409, "hr", "POST", p+"/issue", m{"employee_no": d.no("other")})
	d.call(409, "hr", "PATCH", p, m{"tag": d.prefix, "name": "Laptop", "kind": "device", "condition": "good", "active": false})
	if len(d.call(200, "staff", "GET", "/me/desk?only=items", nil)["items"].([]any)) != 1 {
		t.Error("the laptop is not on their page")
	}
	d.call(200, "hr", "POST", p+"/return", m{"condition": "worn"})
	d.call(200, "hr", "GET", p+"/history", nil)

	if got := d.call(200, "staff", "PATCH", "/me/details", m{"phone": "0700000000", "nextOfKin": "Ann", "bankAccount": "999"}); got["phone"] != "0700000000" || got["nextOfKin"] != "Ann" {
		t.Errorf("details = %v", got)
	}
	if emp, _ := d.st.GetEmployee(d.ctx, d.no("staff")); emp.Attrs["bankAccount"] != nil {
		t.Error("somebody changed their own bank account")
	}
	d.call(200, "staff", "POST", "/me/grievances", m{"category": "Pay", "text": "Short last month"})
	if len(d.call(200, "staff", "GET", "/me/desk?only=grievances", nil)["grievances"].([]any)) != 1 {
		t.Error("the grievance is missing")
	}
	if got := d.call(200, "hr", "POST", "/grievances", m{"employee_no": d.no("staff"), "category": "Working conditions", "text": "Told HR at the gate"}); !strings.HasPrefix(fmt.Sprint(got["reference"]), "GRV-") {
		t.Errorf("HR's grievance has no reference: %v", got)
	}
	d.call(403, "staff", "POST", "/grievances", m{"employee_no": d.no("staff"), "category": "Pay", "text": "x"})

	// Pay day and the staff file on My HR.
	if got := d.call(200, "staff", "GET", "/me/desk?only=next_pay_day", nil); got["next_pay_day"] != "" {
		t.Errorf("no pay day is set yet, got %v", got["next_pay_day"])
	}
	set := d.call(200, "hr", "GET", "/hr-settings", nil)
	set["pay_day"], set["probation_days"] = "31", 400
	d.call(400, "hr", "PATCH", "/hr-settings", set)
	set["probation_days"] = 90
	d.call(200, "hr", "PATCH", "/hr-settings", set)
	pay, _ := time.Parse("2006-01-02", fmt.Sprint(d.call(200, "staff", "GET", "/me/desk?only=next_pay_day", nil)["next_pay_day"]))
	if pay.IsZero() || pay.Weekday() == time.Saturday || pay.Weekday() == time.Sunday || pay.Before(time.Now().AddDate(0, 0, -1)) {
		t.Errorf("next pay day %v", pay)
	}
	missing := fmt.Sprint(d.call(200, "staff", "GET", "/me/desk?only=documents_missing", nil)["documents_missing"])
	if !strings.Contains(missing, "National ID") || strings.Contains(missing, "Next of kin") || strings.Contains(missing, "Phone") {
		t.Errorf("documents missing: %s", missing)
	}

	// The trail in words: HR reads it, staff do not.
	d.call(403, "staff", "GET", "/hr-changes", nil)
	trail := fmt.Sprint(d.call(200, "hr", "GET", "/hr-changes", nil)["items"])
	for _, want := range []string{"Recorded a medical check for", "Issued "} {
		if !strings.Contains(trail, want) {
			t.Errorf("the trail lacks %q: %.400s", want, trail)
		}
	}

	saved := d.call(200, "staff", "POST", "/me/reports", m{"name": "Mine", "definition": m{"source": "staff"}})
	d.call(404, "other", "DELETE", "/me/reports/"+saved["id"].(string), nil)
	d.call(404, "other", "POST", "/me/report-schedules", m{"saved_report_id": saved["id"], "title": "Mine", "frequency": "weekly"})
	d.call(200, "staff", "POST", "/me/report-schedules", m{"saved_report_id": saved["id"], "title": "Mine", "frequency": "weekly"})
	d.sql(`UPDATE erp_report_schedules SET next_on = CURRENT_DATE - 1`)
	for range 2 { // the second run finds nothing due
		if err := d.st.SendDueReports(d.ctx, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	ready := 0
	for _, n := range d.call(200, "staff", "GET", "/me/desk?only=notices", nil)["notices"].([]any) {
		if strings.HasPrefix(n.(m)["title"].(string), "Your report is ready") {
			ready++
		}
	}
	if ready != 1 {
		t.Errorf("told %d times", ready)
	}

	req := d.call(201, "hr", "POST", "/recruitment/requisitions", m{"title": "Clerk " + d.prefix, "headcount": 1})
	rp := "/recruitment/requisitions/" + req["id"].(string) + "/status"
	d.call(200, "hr", "POST", rp, m{"status": "pending_approval"})
	d.call(403, "hr", "POST", rp, m{"status": "open"})
	d.call(200, "director", "POST", rp, m{"status": "open"})
	app := d.call(201, "hr", "POST", "/recruitment/applications", m{"requisition_id": req["id"], "full_name": "Ann Bee", "email": strings.ToLower(d.prefix) + "@cand.test"})
	ap := "/recruitment/applications/" + app["application"].(m)["id"].(string)
	d.call(200, "hr", "POST", ap+"/interviews", m{"scheduled_at": time.Now().Add(time.Hour).Format(time.RFC3339), "mode": "panel", "interviewer_employee_no": d.no("manager")})
	d.call(409, "hr", "POST", ap+"/offer", m{"monthly_gross": 900000})
	for _, to := range []string{"screening", "interview", "offer"} {
		d.call(200, "hr", "POST", ap+"/advance", m{"stage": to})
	}
	d.call(200, "hr", "POST", ap+"/offer", m{"monthly_gross": 900000, "start_date": day(14)})
	d.call(200, "hr", "POST", ap+"/offer", m{"monthly_gross": 950000, "start_date": day(14)})
	detail := d.call(200, "hr", "GET", ap+"/detail", nil)
	if detail["offer"].(m)["monthly_gross"] != 950000.0 || len(detail["interviews"].([]any)) != 1 {
		t.Errorf("detail = %v", detail)
	}
	d.call(200, "hr", "PATCH", "/recruitment/interviews/"+detail["interviews"].([]any)[0].(m)["id"].(string), m{"outcome": "pass", "score": 4.5})
	d.call(200, "hr", "POST", ap+"/advance", m{"stage": "rejected", "reason": "Withdrew"})
	if got, _ := d.call(200, "hr", "GET", ap, nil)["application"].(map[string]any); got["reached_stage"] != "offer" {
		t.Errorf("a rejected application should say how far it got, got %v", got["reached_stage"])
	}
	if got := d.call(200, "hr", "POST", ap+"/restore", nil); got["stage"] != "offer" {
		t.Errorf("restored to %v", got["stage"])
	}

	d.sql(`INSERT INTO erp_training_courses (code, name) VALUES ($1, 'Forklift')`, d.prefix)
	assign := m{"course_code": d.prefix, "employee_nos": []string{d.no("staff"), d.no("other")}, "date": day(3)}
	if got := d.call(200, "hr", "POST", "/training/assign", assign); got["booked"] != 2.0 {
		t.Errorf("booked %v", got)
	}
	d.call(409, "hr", "POST", "/training/assign", assign)
}
