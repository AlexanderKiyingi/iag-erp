package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
)

// person is one signed-in caller of the chain endpoints.
type person struct {
	who    string // an employee key from deskRoles, linking the token to a staff record
	email  string
	perms  []string
	groups []string
	super  bool
}

type chainRig struct {
	*desks
	router *gin.Engine
}

// newChainRig is the desks company with APPROVAL_CHAINS_FROM_DB on (or off)
// behind a router that has payroll enabled.
func newChainRig(t *testing.T, chainsOn bool) *chainRig {
	d := newDesks(t)
	// The chainstore tables are shared across runs; start from the seed.
	for _, q := range []string{
		`DELETE FROM approval_chain_changes WHERE service = 'erp'`,
		`DELETE FROM approval_chain_desks WHERE service = 'erp'`,
		`DELETE FROM approval_chains WHERE service = 'erp'`,
	} {
		_, _ = d.pool.Exec(d.ctx, q) // tables may not exist yet on a fresh database
	}
	if chainsOn {
		if err := d.st.UseChainStore(d.ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, who := range []string{"hr", "director", "finance", "payer", "staff"} {
		d.sql(`UPDATE erp_employees SET user_id = $1 WHERE employee_no = $2`, d.sub(who), d.no(who))
	}
	r := NewRouter(RouterDeps{API: d.api, StrictRBAC: true, PayrollEnabled: true, PlatformAuth: d.auth})
	return &chainRig{desks: d, router: r}
}

func (r *chainRig) do(p person, method, path string, body any) (int, map[string]any) {
	r.t.Helper()
	claims := jwt.MapClaims{"iss": "test", "aud": []string{"iag.erp"}, "sub": r.sub(p.who).String(),
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "email": p.email,
		"principal_type": "user", "permissions": p.perms, "groups": p.groups, "is_superuser": p.super}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = "k"
	signed, err := token.SignedString(r.key)
	if err != nil {
		r.t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+signed)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (r *chainRig) expect(want int, p person, method, path string, body any) map[string]any {
	r.t.Helper()
	code, out := r.do(p, method, path, body)
	if code != want {
		r.t.Fatalf("%s %s: got %d, want %d: %v", method, path, code, want, out)
	}
	return out
}

func (r *chainRig) newRun(createdBy string) uuid.UUID {
	r.t.Helper()
	id := uuid.New()
	ref := r.prefix + "-" + id.String()[:6]
	// A period no real run uses; a posted one stays behind in the table.
	period := fmt.Sprintf("%04d-%02d", 3000+int(id[0])*20+int(id[1])%20, 1+int(id[2])%12)
	r.sql(`INSERT INTO erp_payroll_runs (id, run_ref, period, status, created_by_employee_no) VALUES ($1, $2, $3, 'draft', $4)`,
		id, ref, period, createdBy)
	return id
}

func (r *chainRig) chainKey(table string, id uuid.UUID) string {
	r.t.Helper()
	var k string
	if err := r.pool.QueryRow(r.ctx, `SELECT chain_key FROM `+table+` WHERE id = $1`, id).Scan(&k); err != nil {
		r.t.Fatal(err)
	}
	return k
}

func (r *chainRig) status(id uuid.UUID) string {
	r.t.Helper()
	var s string
	if err := r.pool.QueryRow(r.ctx, `SELECT status FROM erp_payroll_runs WHERE id = $1`, id).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *chainRig) people() (prep, boss, payer, admin, confirmer person) {
	prep = person{who: "hr", email: "prep@example.test", perms: []string{"erp.run_payroll", "erp.view_payroll"}}
	boss = person{who: "director", email: "boss@example.test", perms: []string{"erp.run_payroll", "erp.approve_payroll", "erp.view_payroll"}}
	payer = person{who: "payer", email: "payer@example.test", perms: []string{"erp.post_payroll", "erp.run_payroll", "erp.view_payroll"}}
	admin = person{who: "finance", email: "admin@example.test", perms: []string{"erp.manage_approval_chains"}}
	confirmer = person{who: "finance", email: "confirm@example.test",
		perms: []string{"erp.manage_approval_chains", "finance.confirm_money_approval_chains"}}
	return
}

func deskKeys(def map[string]any) []string {
	var out []string
	for _, d := range def["desks"].([]any) {
		out = append(out, d.(map[string]any)["key"].(string))
	}
	return out
}

func TestStoredChainsSeedTodaysDesks(t *testing.T) {
	r := newChainRig(t, true)
	prep, _, _, _, _ := r.people()

	pay := r.expect(200, prep, "GET", "/approval-chains/payroll_run", nil)
	if got, want := deskKeys(pay), store.ChainStages(store.SubjectPayrollRun)[1:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("payroll desks %v, want %v", got, want)
	}
	if pay["movesMoney"] != true {
		t.Error("payroll must move money")
	}
	perms := map[string]string{}
	for _, d := range pay["desks"].([]any) {
		m := d.(map[string]any)
		perms[m["key"].(string)], _ = m["requiredPerm"].(string)
	}
	for stage, want := range map[string]string{"submitted": "erp.run_payroll", "accounts_approved": "erp.run_payroll",
		"gm_approved": "erp.run_payroll", "ceo_approved": "erp.approve_payroll", "paid": "erp.post_payroll"} {
		if perms[stage] != want {
			t.Errorf("payroll desk %s asks for %q, want %q", stage, perms[stage], want)
		}
	}
	leave := r.expect(200, prep, "GET", "/approval-chains/leave_request", nil)
	if got, want := deskKeys(leave), store.ChainStages(store.SubjectLeaveRequest)[1:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("leave desks %v, want %v", got, want)
	}
	if leave["movesMoney"] != false {
		t.Error("leave does not move money")
	}

	// The list of trails keeps its shape, with the same stages as before.
	id := r.newRun(r.no("hr"))
	trail := r.expect(200, prep, "GET", "/payroll/runs/"+id.String()+"/approvals", nil)
	var stages []string
	for _, s := range trail["stages"].([]any) {
		stages = append(stages, s.(string))
	}
	if !reflect.DeepEqual(stages, store.ChainStages(store.SubjectPayrollRun)) {
		t.Fatalf("stages %v", stages)
	}
}

func TestPayrollTerminalHopsKeepTheirVerbsAndGuards(t *testing.T) {
	r := newChainRig(t, true)
	prep, boss, payer, _, _ := r.people()
	run := r.newRun(r.no("hr"))
	path := "/payroll/runs/" + run.String() + "/chain"
	adv := func(to string) map[string]any { return map[string]any{"action": "advance", "to_stage": to} }

	r.expect(200, prep, "POST", path, adv("submitted"))
	if k := r.chainKey("erp_payroll_runs", run); k != "payroll_run@1" {
		t.Fatalf("pinned %q after the first hop", k)
	}
	r.expect(200, prep, "POST", path, adv("accounts_approved"))
	r.expect(200, prep, "POST", path, adv("gm_approved"))

	// The preparer without the approve grant is refused at the hop...
	r.expect(403, prep, "POST", path, adv("ceo_approved"))
	// ...and the preparer WITH it is refused by ApprovePayrollRun itself.
	selfApprover := prep
	selfApprover.perms = append([]string{"erp.approve_payroll"}, prep.perms...)
	if code, _ := r.do(selfApprover, "POST", path, adv("ceo_approved")); code == 200 {
		t.Fatal("the preparer approved their own run")
	}
	if s := r.status(run); s != "draft" {
		t.Fatalf("status %q after a refused self-approval", s)
	}
	r.expect(200, boss, "POST", path, adv("ceo_approved"))
	if s := r.status(run); s != "approved" {
		t.Fatalf("status %q, want approved", s)
	}
	// Release needs erp.post_payroll, not just a chain desk.
	r.expect(403, boss, "POST", path, adv("paid"))
	r.expect(200, payer, "POST", path, adv("paid"))
	if s := r.status(run); s != "posted" {
		t.Fatalf("status %q, want posted", s)
	}
}

func TestPinnedVersionSurvivesAConfirmedChange(t *testing.T) {
	r := newChainRig(t, true)
	prep, boss, _, admin, confirmer := r.people()
	adv := func(to string) map[string]any { return map[string]any{"action": "advance", "to_stage": to} }

	old := r.newRun(r.no("hr"))
	oldPath := "/payroll/runs/" + old.String() + "/chain"
	r.expect(200, prep, "POST", oldPath, adv("submitted"))

	// Draft v2: GM approval replaced by a legal review.
	cur := r.expect(200, admin, "GET", "/admin/approval-chains", nil)
	var def map[string]any
	for _, it := range cur["items"].([]any) {
		m := it.(map[string]any)
		if m["key"] == "payroll_run" {
			def = m["active"].(map[string]any)
		}
	}
	if def == nil {
		t.Fatalf("no active payroll definition in %v", cur)
	}
	desks := def["desks"].([]any)
	var next []any
	for _, d := range desks {
		m := d.(map[string]any)
		if m["key"] == "gm_approved" {
			m = map[string]any{"key": "legal_review", "label": "Legal review", "groups": []string{}, "rolePatterns": []string{".*"}}
		}
		next = append(next, m)
	}
	def["desks"] = next

	// Dropping a desk the code acts on is refused.
	var trimmed []any
	for _, d := range next {
		if d.(map[string]any)["key"] != "ceo_approved" {
			trimmed = append(trimmed, d)
		}
	}
	bad := map[string]any{"label": def["label"], "terminalLabel": def["terminalLabel"], "desks": trimmed}
	r.expect(400, admin, "PUT", "/admin/approval-chains/payroll_run", bad)

	// Drafted by somebody who holds the confirm grant: even so, a money chain
	// needs a second person, and that person needs the grant too.
	r.expect(200, confirmer, "PUT", "/admin/approval-chains/payroll_run", def)
	r.expect(409, confirmer, "POST", "/admin/approval-chains/payroll_run/confirm", map[string]any{})
	r.expect(403, admin, "POST", "/admin/approval-chains/payroll_run/confirm", map[string]any{})
	second := confirmer
	second.email = "second@example.test"
	r.expect(200, second, "POST", "/admin/approval-chains/payroll_run/confirm", map[string]any{})

	// The run that started on v1 still walks v1: gm_approved is its desk.
	r.expect(200, prep, "POST", oldPath, adv("gm_approved"))
	trail := r.expect(200, prep, "GET", "/payroll/runs/"+old.String()+"/approvals", nil)
	if trail["chain"] != "payroll_run@1" {
		t.Fatalf("chain %v", trail["chain"])
	}
	r.expect(200, boss, "POST", oldPath, adv("ceo_approved"))

	// A new run is on v2: no GM desk, a legal review instead.
	fresh := r.newRun(r.no("hr"))
	freshPath := "/payroll/runs/" + fresh.String() + "/chain"
	r.expect(400, prep, "POST", freshPath, adv("gm_approved"))
	r.expect(200, prep, "POST", freshPath, adv("legal_review"))
	if k := r.chainKey("erp_payroll_runs", fresh); k != "payroll_run@2" {
		t.Fatalf("pinned %q, want payroll_run@2", k)
	}
	trail = r.expect(200, prep, "GET", "/payroll/runs/"+fresh.String()+"/approvals", nil)
	if !strings.Contains(toJSON(trail["stages"]), "legal_review") || trail["chain"] != "payroll_run@2" {
		t.Fatalf("trail %v", trail)
	}
	// The GM version is still readable for old trackers.
	r.expect(200, prep, "GET", "/approval-chains/payroll_run@1", nil)
}

func TestADeskCanBeHeldByAGroup(t *testing.T) {
	r := newChainRig(t, true)
	prep, _, _, admin, confirmer := r.people()
	adv := func(to string) map[string]any { return map[string]any{"action": "advance", "to_stage": to} }

	cur := r.expect(200, admin, "GET", "/approval-chains/payroll_run", nil)
	for _, d := range cur["desks"].([]any) {
		if d.(map[string]any)["key"] == "accounts_approved" {
			d.(map[string]any)["groups"] = []string{"Payroll Accountants"}
			d.(map[string]any)["rolePatterns"] = []string{}
		}
	}
	r.expect(200, admin, "PUT", "/admin/approval-chains/payroll_run", cur)
	r.expect(200, confirmer, "POST", "/admin/approval-chains/payroll_run/confirm", map[string]any{})

	run := r.newRun(r.no("hr"))
	path := "/payroll/runs/" + run.String() + "/chain"
	r.expect(200, prep, "POST", path, adv("submitted"))
	out := r.expect(403, prep, "POST", path, adv("accounts_approved"))
	if out["code"] != "not_desk_holder" {
		t.Fatalf("refusal %v", out)
	}
	member := prep
	member.groups = []string{"payroll accountants"}
	r.expect(200, member, "POST", path, adv("accounts_approved"))
}

func TestLeaveChainOnStoredDesks(t *testing.T) {
	r := newChainRig(t, true)
	hod := person{who: "manager", email: "hod@example.test", perms: []string{"erp.change_leave", "erp.view_leave", "erp.approve_leave"}}
	staff := r.no("staff")
	start := time.Now().UTC().AddDate(0, 0, 30)
	for start.Weekday() != time.Monday {
		start = start.AddDate(0, 0, 1)
	}
	d0 := start.Format("2006-01-02")
	lr, err := r.st.CreateLeaveRequest(r.ctx, store.CreateLeaveRequestInput{EmployeeNo: staff, LeaveTypeCode: "ANNUAL",
		StartsOn: d0, EndsOn: d0})
	if err != nil {
		t.Skipf("leave fixture unavailable: %v", err) // balance rules differ per database
	}
	path := "/leave-requests/" + lr.ID.String() + "/chain"
	r.expect(200, hod, "POST", path, map[string]any{"action": "advance", "to_stage": "submitted"})
	if k := r.chainKey("erp_leave_requests", lr.ID); k != "leave_request@1" {
		t.Fatalf("pinned %q", k)
	}
	noGrant := hod
	noGrant.perms = []string{"erp.change_leave", "erp.view_leave"}
	r.expect(403, noGrant, "POST", path, map[string]any{"action": "advance", "to_stage": "approved"})
	r.expect(200, hod, "POST", path, map[string]any{"action": "advance", "to_stage": "approved"})
	got, err := r.st.GetLeaveRequest(r.ctx, lr.ID)
	if err != nil || got.Status != "approved" {
		t.Fatalf("leave %v err %v: the terminal hop must run DecideLeaveRequest", got, err)
	}
}

func TestRouterMountsStoredChainRoutesWithoutClashing(t *testing.T) {
	r := newChainRig(t, true)
	for _, want := range [][2]string{
		{"GET", "/api/v1/approval-chains"}, {"GET", "/api/v1/approval-chains/:chain"},
		{"GET", "/api/v1/admin/approval-chains"}, {"PUT", "/api/v1/admin/approval-chains/:chain"},
		{"POST", "/api/v1/admin/approval-chains/:chain/confirm"}, {"POST", "/api/v1/admin/approval-chains/reload"},
		{"POST", "/api/v1/payroll/runs/:id/chain"}, {"GET", "/api/v1/leave-requests/:id/approvals"},
	} {
		if !hasRoute(r.router, want[0], want[1]) {
			t.Errorf("missing route %s %s", want[0], want[1])
		}
	}
	// Admin routes need the manage grant.
	nobody := person{who: "staff", email: "n@example.test", perms: []string{"erp.view_payroll"}}
	r.expect(403, nobody, "GET", "/admin/approval-chains", nil)
}

func TestSwitchOffLeavesTheDesksInCode(t *testing.T) {
	r := newChainRig(t, false)
	prep, _, _, _, _ := r.people()
	run := r.newRun(r.no("hr"))
	path := "/payroll/runs/" + run.String() + "/chain"
	r.expect(200, prep, "POST", path, map[string]any{"action": "advance", "to_stage": "submitted"})
	if k := r.chainKey("erp_payroll_runs", run); k != "" {
		t.Fatalf("pinned %q with the switch off", k)
	}
	trail := r.expect(200, prep, "GET", "/payroll/runs/"+run.String()+"/approvals", nil)
	if _, has := trail["chain"]; has {
		t.Fatalf("chain key present with the switch off: %v", trail)
	}
	if code, _ := r.do(prep, "GET", "/approval-chains/payroll_run", nil); code != 404 {
		t.Fatalf("stored-chain routes answer %d with the switch off", code)
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
