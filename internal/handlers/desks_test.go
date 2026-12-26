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
	auth   *appmw.PlatformAuth
	api    *API
	key    *rsa.PrivateKey
	prefix string
}

var deskRoles = map[string][]string{
	"hr":      {"erp.view_employee", "erp.change_employee", "erp.view_hr_records", "erp.change_hr_records", "erp.view_disciplinary", "erp.change_disciplinary", "erp.view_recruitment", "erp.change_recruitment", "erp.change_training"},
	"finance": {"erp.post_payroll"},
	// payer is a second person in Finance: whoever approved something does not pay it.
	"payer":    {"erp.post_payroll"},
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
	d.api = &API{Cfg: &config.Config{ServiceName: "erp-test", FinanceClientID: "iag-finance"}, Store: st}
	d.auth = appmw.NewPlatformAuth(appmw.PlatformAuthOptions{Mode: "jwt", Verifier: verifier})
	d.router = NewRouter(RouterDeps{API: d.api, StrictRBAC: true, PayrollEnabled: true, PlatformAuth: d.auth})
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

// sub is who's sign-in id: the same on every call, so a test may link it to
// their staff record.
func (d *desks) sub(who string) uuid.UUID { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(d.no(who))) }

func (d *desks) sql(q string, args ...any) {
	d.t.Helper()
	if _, err := d.pool.Exec(d.ctx, q, args...); err != nil {
		d.t.Fatal(err)
	}
}

// call makes a request as somebody and expects a status.
func (d *desks) call(want int, who, method, path string, body any) map[string]any {
	d.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "test", "aud": []string{"iag.erp"}, "sub": d.sub(who).String(),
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
	d.confirmSettings(d.call(200, "hr", "PATCH", "/hr-settings", s))
}

// confirmSettings has the director confirm limits and Finance rates.
func (d *desks) confirmSettings(saved map[string]any) {
	d.t.Helper()
	pending, _ := saved["pending"].([]any)
	for _, p := range pending {
		who := map[string]string{"limits": "director", "rates": "finance"}[p.(m)["kind"].(string)]
		d.call(200, who, "POST", "/hr-settings/changes/"+p.(m)["id"].(string)+"/decide", m{"approve": true})
	}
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
	// Finance approved it, so somebody else in Finance pays it.
	d.call(409, "finance", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "mobile_money"})
	voucher := d.call(200, "payer", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "mobile_money"})
	if voucher["total"] != 310000.0 {
		t.Fatalf("voucher = %v", voucher)
	}
	d.call(409, "payer", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "mobile_money"})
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
	paid := d.call(200, "payer", "POST", "/payment-vouchers", m{"ids": []any{made["id"]}, "method": "bank_transfer"})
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
	propose["successor_employee_no"] = d.no("staff")
	d.call(409, "hr", "POST", path+"/dismissal", propose) // nobody takes over from themselves
	propose["successor_employee_no"] = d.no("manager")
	d.call(200, "hr", "POST", path+"/dismissal", propose)
	waiting := find(d, d.call(200, "director", "GET", "/disciplinary/dismissals", nil), "case_id", id)
	if waiting["successor"] != "manager Test" {
		t.Errorf("successor named at proposal = %v", waiting["successor"])
	}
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

	// Items come from inventory now: a new one cannot be typed in. One typed in
	// before that still works as it did.
	d.call(409, "hr", "POST", "/staff-items", m{"tag": d.prefix, "name": "Laptop", "kind": "device", "condition": "good"})
	var itemID string
	if err := d.pool.QueryRow(d.ctx, `INSERT INTO erp_staff_items (tag, name, kind, condition) VALUES ($1, 'Laptop', 'device', 'good') RETURNING id::text`,
		d.prefix).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	p := "/staff-items/" + itemID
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

// The template's row actions on attendance, leave, casual days and reviews.
func TestTemplateGapActions(t *testing.T) {
	d := newDesks(t)
	extra := []string{"erp.change_attendance", "erp.view_attendance", "erp.approve_leave", "erp.view_leave", "erp.change_performance", "erp.view_performance"}
	saved := deskRoles["hr"]
	deskRoles["hr"] = append(append([]string{}, saved...), extra...)
	deskRoles["other"] = deskRoles["hr"]
	defer func() { deskRoles["hr"], deskRoles["other"] = saved, nil }()
	empID := func(who string) string {
		var id string
		if err := d.pool.QueryRow(d.ctx, `SELECT id FROM erp_employees WHERE employee_no = $1`, d.no(who)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Attendance: correct, see the originals, undo; never your own day.
	var att string
	if err := d.pool.QueryRow(d.ctx, `INSERT INTO erp_attendance_records (employee_id, work_date, clock_in, clock_out, status)
		VALUES ($1, $2::date, $2::date + time '09:40', $2::date + time '17:00', 'present') RETURNING id`, empID("staff"), day(-2)).Scan(&att); err != nil {
		t.Fatal(err)
	}
	in := day(-2) + "T08:00:00+03:00"
	d.call(409, "hr", "POST", "/attendance/"+att+"/correct", m{"clock_in": in, "note": " "})
	got := d.call(200, "hr", "POST", "/attendance/"+att+"/correct", m{"clock_in": in, "clock_out": day(-2) + "T17:00:00+03:00", "note": "Gate reader was down"})
	if got["correction_note"] != "Gate reader was down" || got["original_clock_in"] == nil || got["corrected_by"] == "" {
		t.Errorf("correction not kept: %v", got)
	}
	d.call(403, "staff", "POST", "/attendance/"+att+"/correct", m{"absent": true, "note": "x"})
	got = d.call(200, "hr", "POST", "/attendance/"+att+"/undo-correction", nil)
	if got["corrected_at"] != nil {
		t.Errorf("undo left the correction: %v", got)
	}
	// The change time moves forward on an undo too, so the app re-reads the list.
	if got["updated_at"] == got["created_at"] {
		t.Errorf("undo did not move the change time: %v", got)
	}
	var mine string
	if err := d.pool.QueryRow(d.ctx, `INSERT INTO erp_attendance_records (employee_id, work_date, status) VALUES ($1, $2, 'present') RETURNING id`,
		empID("hr"), day(-2)).Scan(&mine); err != nil {
		t.Fatal(err)
	}
	d.call(409, "hr", "POST", "/attendance/"+mine+"/correct", m{"absent": true, "note": "my own"})

	// A note asking somebody to explain a day goes once a day.
	if r := d.call(200, "hr", "POST", "/employees/"+d.no("staff")+"/attendance-note", m{"date": day(-2), "kind": "Late", "detail": "Came at 9:40"}); r["sent"].(float64) != 1 {
		t.Errorf("note not sent: %v", r)
	}
	if r := d.call(200, "hr", "POST", "/employees/"+d.no("staff")+"/attendance-note", m{"date": day(-2), "kind": "Late"}); r["already_sent"].(float64) != 1 {
		t.Errorf("note sent twice: %v", r)
	}
	d.call(403, "staff", "POST", "/employees/"+d.no("manager")+"/attendance-note", m{"date": day(-2), "kind": "Late"})

	// A grievance can carry a short title.
	d.call(400, "staff", "POST", "/me/grievances", m{"category": "Pay", "title": strings.Repeat("x", 81), "text": "Short paid"})
	d.call(200, "staff", "POST", "/me/grievances", m{"category": "Pay", "title": "  Overtime   missing ", "text": "Short paid in November"})
	if g := d.call(200, "staff", "GET", "/me/desk?only=grievances", nil)["grievances"].([]any); len(g) != 1 || g[0].(m)["title"] != "Overtime missing" {
		t.Errorf("grievance title: %v", g)
	}

	// Leave: a decided request goes back to waiting; not a past one, not your own.
	var leave, past, own string
	ins := `INSERT INTO erp_leave_requests (employee_id, leave_type_id, starts_on, ends_on, days, status, decided_at)
		VALUES ($1, (SELECT id FROM erp_leave_types WHERE code = 'STUDY'), $2, $2, 1, $3, NOW()) RETURNING id`
	for _, r := range []struct {
		dst          *string
		who, on, how string
	}{{&leave, "staff", day(10), "approved"}, {&past, "staff", day(-10), "approved"}, {&own, "hr", day(10), "rejected"}} {
		if err := d.pool.QueryRow(d.ctx, ins, empID(r.who), r.on, r.how).Scan(r.dst); err != nil {
			t.Fatal(err)
		}
	}
	d.call(403, "manager", "POST", "/leave-requests/"+leave+"/reopen", m{"note": "x"})
	got = d.call(200, "hr", "POST", "/leave-requests/"+leave+"/reopen", m{"note": "Dates clash with stock count"})
	if got["status"] != "pending" {
		t.Errorf("reopen: %v", got)
	}
	d.call(409, "hr", "POST", "/leave-requests/"+leave+"/reopen", m{})
	d.call(409, "hr", "POST", "/leave-requests/"+past+"/reopen", m{})
	d.call(409, "hr", "POST", "/leave-requests/"+own+"/reopen", m{})

	// Casual days: approve everything waiting that somebody else recorded.
	w := d.call(200, "hr", "POST", "/casuals", m{"name": "Casual " + d.prefix, "job": "Loader", "site": "Kampala", "started_on": day(-30), "daily_rate": 20000, "phone": d.prefix})
	d.call(200, "hr", "POST", "/casual-sheet", m{"date": day(-1), "rows": []any{m{"casual_id": w["id"], "worked": true}}})
	d.call(200, "hr", "POST", "/casual-sheet", m{"date": day(-3), "rows": []any{m{"casual_id": w["id"], "worked": true}}})
	if r := d.call(200, "other", "POST", "/casual-sheet/approve-waiting", nil); r["days"].(float64) < 2 {
		t.Errorf("approve waiting: %v", r)
	}
	d.call(409, "other", "POST", "/casual-sheet/approve-waiting", nil)

	// Reviews: calibrate at calibration only, with a reason for a change; reset to draft.
	var cycle, review string
	if err := d.pool.QueryRow(d.ctx, `INSERT INTO erp_review_cycles (code, name, period_start, period_end, status)
		VALUES ($1, 'Cycle', '2026-01-01', '2026-06-30', 'open') RETURNING id`, "C"+d.prefix).Scan(&cycle); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.pool.Exec(context.Background(), `DELETE FROM erp_review_cycles WHERE id = $1`, cycle) })
	if err := d.pool.QueryRow(d.ctx, `INSERT INTO erp_performance_reviews (cycle_id, employee_id, status, overall_rating, manager_comments)
		VALUES ($1, $2, 'manager_review', 3, 'Solid') RETURNING id`, cycle, empID("staff")).Scan(&review); err != nil {
		t.Fatal(err)
	}
	rp := "/performance/reviews/" + review
	d.call(409, "hr", "POST", rp+"/calibrate", m{"overall_rating": 4, "reason": "Peer evidence"})
	d.sql(`UPDATE erp_performance_reviews SET status = 'calibration' WHERE id = $1`, review)
	d.call(409, "hr", "POST", rp+"/calibrate", m{"overall_rating": 4})
	d.call(400, "hr", "POST", rp+"/calibrate", m{"overall_rating": 7, "reason": "x"})
	d.call(403, "manager", "POST", rp+"/calibrate", m{"overall_rating": 4, "reason": "x"})
	got = d.call(200, "hr", "POST", rp+"/calibrate", m{"overall_rating": 4, "reason": "Peer evidence"})
	if got["status"] != "calibration" {
		t.Errorf("calibrate moved the review: %v", got)
	}
	var rating float64
	var note string
	if err := d.pool.QueryRow(d.ctx, `SELECT overall_rating, calibration_note FROM erp_performance_reviews WHERE id = $1`, review).Scan(&rating, &note); err != nil || rating != 4 || note != "Peer evidence" {
		t.Errorf("calibration stored %v %q %v", rating, note, err)
	}
	got = d.call(200, "hr", "POST", rp+"/reset", nil)
	if got["status"] != "draft" {
		t.Errorf("reset: %v", got)
	}
	d.call(409, "hr", "POST", rp+"/reset", nil)
	d.sql(`UPDATE erp_performance_reviews SET status = 'acknowledged' WHERE id = $1`, review)
	d.call(409, "hr", "POST", rp+"/reset", nil)
}

// The seven policy controls agreed on 2026-12-21.
func TestPolicyControls(t *testing.T) {
	d := newDesks(t)
	d.setRates()

	// 1. Limits wait for the director, rates for Finance; the rest saves at once.
	s := d.call(200, "hr", "GET", "/hr-settings", nil)
	was := s["director_above"]
	s["director_above"], s["night_allowance"], s["pay_day"] = 123456, 7777, "last"
	saved := d.call(200, "hr", "PATCH", "/hr-settings", s)
	if saved["director_above"] != was || saved["pay_day"] != "last" {
		t.Errorf("limits changed before the director confirmed, or the pay day did not save: %v %v", saved["director_above"], saved["pay_day"])
	}
	ids := map[string]string{}
	for _, p := range saved["pending"].([]any) {
		ids[p.(m)["kind"].(string)] = p.(m)["id"].(string)
	}
	if ids["limits"] == "" || ids["rates"] == "" {
		t.Fatalf("pending = %v", saved["pending"])
	}
	decide := func(want int, who, kind string, body m) map[string]any {
		return d.call(want, who, "POST", "/hr-settings/changes/"+ids[kind]+"/decide", body)
	}
	decide(403, "finance", "limits", m{"approve": true})
	decide(403, "hr", "limits", m{"approve": true})
	decide(409, "director", "limits", m{"approve": false})
	if got := decide(200, "director", "limits", m{"approve": true}); got["director_above"] != 123456.0 {
		t.Errorf("after the director: %v", got["director_above"])
	}
	decide(409, "director", "limits", m{"approve": true}) // already decided
	decide(403, "director", "rates", m{"approve": true})
	if got := decide(200, "finance", "rates", m{"approve": true}); got["night_allowance"] != 7777.0 {
		t.Errorf("after Finance: %v", got["night_allowance"])
	}
	d.call(403, "staff", "GET", "/hr-settings/changes", nil)
	if n := len(d.call(200, "director", "GET", "/hr-settings/changes", nil)["items"].([]any)); n < 2 {
		t.Errorf("%d changes in the history", n)
	}
	// Nobody confirms their own proposal.
	saved2 := deskRoles["hr"]
	deskRoles["hr"] = append(append([]string{}, saved2...), "erp.approve_payroll")
	s["director_above"] = 222222
	own := d.call(200, "hr", "PATCH", "/hr-settings", s)["pending"].([]any)[0].(m)["id"].(string)
	d.call(409, "hr", "POST", "/hr-settings/changes/"+own+"/decide", m{"approve": true})
	d.call(200, "hr", "POST", "/hr-settings/changes/"+own+"/withdraw", nil)
	deskRoles["hr"] = saved2

	// 3 and 4. A daily rate is a pay figure; limited HR sees its own departments.
	ops, other := "O"+d.prefix, "X"+d.prefix
	d.sql(`INSERT INTO erp_departments (code, name) VALUES ($1, 'Ops'), ($2, 'Other')`, ops, other)
	d.sql(`UPDATE erp_employees SET department_id = (SELECT id FROM erp_departments WHERE code = $1) WHERE employee_no = ANY($2)`,
		ops, []string{d.no("manager"), d.no("staff")})
	theirs := d.call(200, "hr", "POST", "/casuals", m{"name": "Far " + d.prefix, "job": "Loader", "site": "Gulu", "department_code": other,
		"started_on": day(-30), "daily_rate": 20000, "phone": d.prefix})
	ours := d.call(200, "hr", "POST", "/casuals", m{"name": "Near " + d.prefix, "job": "Loader", "site": "Kampala", "department_code": ops,
		"started_on": day(-200), "daily_rate": 15000, "phone": d.prefix + "2"})
	if theirs["daily_rate"] != nil {
		t.Errorf("HR without the pay grant sees the rate: %v", theirs["daily_rate"])
	}
	deskRoles["hr"] = append(append([]string{}, saved2...), "erp.view_compensation")
	if r := find(d, d.call(200, "hr", "GET", "/casuals", nil), "id", theirs["id"]); r["daily_rate"] != 20000.0 {
		t.Errorf("with the pay grant: %v", r["daily_rate"])
	}
	deskRoles["hr"] = saved2
	// Editing without the pay grant keeps the rate it cannot see.
	d.call(200, "hr", "PATCH", "/casuals/"+theirs["id"].(string), m{"name": "Far " + d.prefix, "job": "Driver", "site": "Gulu",
		"department_code": other, "started_on": day(-30), "daily_rate": 1})
	var rate float64
	if err := d.pool.QueryRow(d.ctx, `SELECT daily_rate FROM erp_casual_workers WHERE id = $1`, theirs["id"]).Scan(&rate); err != nil || rate != 20000 {
		t.Errorf("rate after an edit without the pay grant = %v %v", rate, err)
	}
	limited, err := d.st.ListCasuals(d.ctx, store.CasualScope{Departments: []string{ops}})
	if err != nil || !strings.Contains(string(limited), "Near "+d.prefix) || strings.Contains(string(limited), "Far "+d.prefix) {
		t.Errorf("limited HR sees %s %v", limited, err)
	}

	// 5. Six months is a hard stop, unless HR extends with a reason.
	sheet := func(want int, who string) {
		d.call(want, who, "POST", "/casual-sheet", m{"date": day(-1), "rows": []any{m{"casual_id": ours["id"], "worked": true}}})
	}
	sheet(409, "hr")
	ext := "/casuals/" + ours["id"].(string) + "/extend"
	d.call(409, "hr", "POST", ext, m{"until": day(30)})
	d.call(409, "hr", "POST", ext, m{"until": day(400), "reason": "Harvest"})
	d.call(403, "manager", "POST", ext, m{"until": day(30), "reason": "Harvest"})
	if got := d.call(200, "hr", "POST", ext, m{"until": day(30), "reason": "Harvest runs late"}); got["extension_reason"] != "Harvest runs late" {
		t.Errorf("extension = %v", got)
	}
	sheet(200, "hr")

	// 6. A manager claims for casual workers in their own department.
	claim := func(want int, who string, casual any) {
		d.call(want, who, "POST", "/staff-requests", m{"kind": "allowance", "title": "Food allowance", "note": "Long shift",
			"starts_on": day(-1), "lines": []any{m{"casual_id": casual, "quantity": 1}}})
	}
	claim(409, "manager", theirs["id"])
	claim(200, "manager", ours["id"])

	// 7. A request never waits on somebody who has left.
	exp := d.call(200, "staff", "POST", "/staff-requests", m{"kind": "expense", "title": "Fuel", "note": "Generator", "amount": 5000,
		"receipt": m{"name": "r.txt", "data_url": receipt}})
	path := "/staff-requests/" + exp["id"].(string)
	d.sql(`UPDATE erp_employees SET status = 'terminated' WHERE employee_no = $1`, d.no("manager"))
	if got := d.call(200, "director", "GET", path, nil); got["can_decide"] != true || got["waiting_on"] != "director Test" {
		t.Errorf("with the manager gone it should wait on theirs: %v %v", got["can_decide"], got["waiting_on"])
	}
	// HR hands it to somebody else.
	d.call(409, "hr", "POST", path+"/reassign", m{"employee_no": d.no("staff")}) // they gain from it
	d.call(403, "manager", "POST", path+"/reassign", m{"employee_no": d.no("other")})
	d.call(200, "hr", "POST", path+"/reassign", m{"employee_no": d.no("other"), "note": "Acting head"})
	if got := d.call(200, "other", "GET", path, nil); got["can_decide"] != true || got["assigned_to"] != "other Test" {
		t.Errorf("after handing it on: %v %v", got["can_decide"], got["assigned_to"])
	}
	if got := d.call(200, "hr", "POST", path+"/reassign", m{"note": "No head yet"}); got["stage"] != "hr" {
		t.Errorf("sent to HR: %v", got["stage"])
	}
	// Nobody left above them at all: HR decides in the manager's place.
	exp2 := d.call(200, "staff", "POST", "/staff-requests", m{"kind": "expense", "title": "Water", "note": "Site", "amount": 3000,
		"receipt": m{"name": "r.txt", "data_url": receipt}})
	d.sql(`UPDATE erp_employees SET status = 'terminated' WHERE employee_no = $1`, d.no("director"))
	if got := d.call(200, "hr", "GET", "/staff-requests/"+exp2["id"].(string), nil); got["can_decide"] != true || got["waiting_on"] != "HR" {
		t.Errorf("with nobody above: %v %v", got["can_decide"], got["waiting_on"])
	}
	trail := fmt.Sprint(d.call(200, "hr", "GET", "/hr-changes", nil)["items"])
	for _, want := range []string{"Proposed a change to the approval limits", "Confirmed the change to the allowance rates", "Extended casual worker Near " + d.prefix} {
		if !strings.Contains(trail, want) {
			t.Errorf("the HR trail is missing %q", want)
		}
	}
}

// How unpaid leave reduces pay is a company setting: IAG's default is the
// fixed 30-day method (decision 2026-12-22), and changing it changes net pay,
// so Finance confirms a change.
func TestPayrollProRataSetting(t *testing.T) {
	d := newDesks(t)
	d.setRates()
	d.sql(`DELETE FROM erp_hr_setting_changes`)
	s := d.call(200, "hr", "GET", "/hr-settings", nil)
	if s["payroll_pro_rata"] != "fixed_30" {
		t.Fatalf("default method = %v, want fixed_30", s["payroll_pro_rata"])
	}
	// A body that leaves the field out is no change, and proposes nothing.
	delete(s, "payroll_pro_rata")
	if got := d.call(200, "hr", "PATCH", "/hr-settings", s); got["payroll_pro_rata"] != "fixed_30" || len(got["pending"].([]any)) != 0 {
		t.Fatalf("omitted field: %v pending %v", got["payroll_pro_rata"], got["pending"])
	}
	s["payroll_pro_rata"] = "fixed_31"
	d.call(400, "hr", "PATCH", "/hr-settings", s)
	s["payroll_pro_rata"] = "working_days"
	saved := d.call(200, "hr", "PATCH", "/hr-settings", s)
	if saved["payroll_pro_rata"] != "fixed_30" {
		t.Fatalf("the method changed before Finance confirmed: %v", saved["payroll_pro_rata"])
	}
	pending := saved["pending"].([]any)
	if len(pending) != 1 || pending[0].(m)["kind"] != "rates" {
		t.Fatalf("pending = %v", pending)
	}
	id := pending[0].(m)["id"].(string)
	d.call(403, "hr", "POST", "/hr-settings/changes/"+id+"/decide", m{"approve": true})
	if got := d.call(200, "finance", "POST", "/hr-settings/changes/"+id+"/decide", m{"approve": true}); got["payroll_pro_rata"] != "working_days" {
		t.Fatalf("after Finance: %v", got["payroll_pro_rata"])
	}
}

// The PAYE table is Finance's to define and reaches HR by Finance's own
// service sign-in. Runs take it; nobody running payroll can pick another.
func TestPayrollTaxTableFromFinance(t *testing.T) {
	d := newDesks(t)
	saved := deskRoles["hr"]
	deskRoles["hr"] = append(append([]string{}, saved...), "erp.run_payroll", "erp.post_payroll", "erp.view_payroll")
	t.Cleanup(func() { deskRoles["hr"] = saved })
	for _, who := range []string{"hr", "finance", "director"} {
		d.sql(`UPDATE erp_employees SET user_id = $1 WHERE employee_no = $2`, d.sub(who), d.no(who))
	}
	clean := func() {
		d.sql(`DELETE FROM erp_payroll_runs WHERE period IN ('2024-06','2024-07')`)
		d.sql(`DELETE FROM erp_payroll_tax_table_setting`)
	}
	clean()
	t.Cleanup(clean)

	// Nothing set: the date rule, and the answer says so.
	got := d.call(200, "hr", "GET", "/payroll/tax-table?period=2024-06", nil)
	if got["tax_table"] != "2023" || got["source"] != "pay_date" {
		t.Fatalf("unset = %v", got)
	}
	d.call(403, "staff", "GET", "/payroll/tax-table", nil)
	d.call(400, "hr", "GET", "/payroll/tax-table?period=nonsense", nil)

	// Only Finance's service sign-in can set it.
	body := m{"tax_table": "2026", "set_by": "FIN-1"}
	d.call(403, "finance", "PUT", "/finance/payroll-tax-table", body)
	d.call(403, "hr", "PUT", "/finance/payroll-tax-table", body)
	d.asService(403, "iag-procurement", "PUT", "/finance/payroll-tax-table", body)
	d.asService(400, "iag-finance", "PUT", "/finance/payroll-tax-table", m{"tax_table": "1999"})
	d.asService(200, "iag-finance", "PUT", "/finance/payroll-tax-table", body)

	got = d.call(200, "hr", "GET", "/payroll/tax-table?period=2024-06", nil)
	if got["tax_table"] != "2026" || got["tax_table_default"] != "2023" || got["source"] != "finance" {
		t.Fatalf("set = %v", got)
	}
	// The runner has no say: a table in the body is ignored.
	run := d.call(201, "hr", "POST", "/payroll/runs", m{"period": "2024-06", "tax_table": "2023"})
	if run["tax_table"] != "2026" || run["tax_table_source"] != "finance" {
		t.Fatalf("run = %v", run)
	}
	// No confirmation step any more: approval is not held up by the table.
	d.call(200, "director", "POST", "/payroll/runs/"+run["id"].(string)+"/approve", nil)

	// Cleared: the date rule again.
	d.asService(200, "iag-finance", "PUT", "/finance/payroll-tax-table", m{"tax_table": ""})
	plain := d.call(201, "hr", "POST", "/payroll/runs", m{"period": "2024-07"})
	if plain["tax_table"] != "2023" || plain["tax_table_source"] != "pay_date" {
		t.Fatalf("plain run = %v", plain)
	}
}
