package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func ptr[T any](v T) *T { return &v }

func TestKPIAchievementAndStatus(t *testing.T) {
	for _, tc := range []struct {
		direction     string
		target, value float64
		want          float64
		status        string
	}{
		{"higher", 100, 100, 100, KPIMet},
		{"higher", 100, 96, 96, KPIClose},
		{"higher", 100, 94, 94, KPIOffTrack},
		{"higher", 100, 500, 120, KPIMet},
		{"lower", 5, 5, 100, KPIMet},
		{"lower", 5, 10, 50, KPIOffTrack},
		{"lower", 5, 0, 120, KPIMet},
		// "No accidents": none is met, one is not.
		{"lower", 0, 0, 120, KPIMet},
		{"lower", 0, 1, 0, KPIOffTrack},
	} {
		got := KPIAchievement(tc.direction, tc.target, tc.value)
		if got != tc.want || kpiStatus(got) != tc.status {
			t.Errorf("%s target %v value %v: got %v %s, want %v %s",
				tc.direction, tc.target, tc.value, got, kpiStatus(got), tc.want, tc.status)
		}
	}
	if KPIScore([]EmployeeKPI{{Active: true, Weight: 1}}) != nil {
		t.Error("no readings must give no score, not zero")
	}
	score := KPIScore([]EmployeeKPI{
		{Active: true, Weight: 3, Achievement: ptr(100.0)},
		{Active: true, Weight: 1, Achievement: ptr(60.0)},
		{Active: false, Weight: 9, Achievement: ptr(0.0)},
	})
	if score == nil || *score != 90 {
		t.Errorf("score = %v, want 90", score)
	}
}

func TestReviewSigningRules(t *testing.T) {
	both := map[string]string{PartyManager: "M", PartyEmployee: "E"}
	for name, tc := range map[string]struct {
		party, status, signer string
		signed                map[string]string
		want                  error
	}{
		"manager signs first":          {PartyManager, "shared", "M", nil, nil},
		"someone else as manager":      {PartyManager, "shared", "X", nil, ErrForbidden},
		"before it is shared":          {PartyManager, "calibration", "M", nil, ErrConflict},
		"employee before manager":      {PartyEmployee, "shared", "E", nil, ErrConflict},
		"employee after manager":       {PartyEmployee, "shared", "E", map[string]string{PartyManager: "M"}, nil},
		"manager for the employee":     {PartyEmployee, "shared", "M", map[string]string{PartyManager: "M"}, ErrForbidden},
		"twice":                        {PartyManager, "shared", "M", map[string]string{PartyManager: "M"}, ErrConflict},
		"hr before employee":           {PartyHR, "shared", "H", map[string]string{PartyManager: "M"}, ErrConflict},
		"hr last":                      {PartyHR, "acknowledged", "H", both, nil},
		"hr is the manager who signed": {PartyHR, "acknowledged", "M", both, ErrConflict},
		"hr is the person reviewed":    {PartyHR, "acknowledged", "E", both, ErrConflict},
		"a party that does not exist":  {"ceo", "shared", "M", nil, ErrBadInput},
	} {
		if err := checkReviewSigner(tc.party, tc.status, "E", "M", tc.signer, tc.signed); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
}

func TestCandidateGoesBackOneStageOnly(t *testing.T) {
	for _, m := range [][2]string{{"screening", "applied"}, {"interview", "screening"}, {"offer", "interview"}} {
		if err := ApplicationStages.Transition(m[0], m[1]); err != nil {
			t.Errorf("%s to %s: %v", m[0], m[1], err)
		}
	}
	for _, m := range [][2]string{{"offer", "applied"}, {"interview", "applied"}, {"hired", "offer"}, {"rejected", "applied"}, {"applied", "interview"}} {
		if err := ApplicationStages.Transition(m[0], m[1]); err == nil {
			t.Errorf("%s to %s should be refused", m[0], m[1])
		}
	}
}

func TestKPIHistoryIsKeptByMonth(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	emp := f.newEmployee("KPI", "")
	k, err := f.store.CreateKPI(ctx, KPIInput{EmployeeNo: emp.EmployeeNo, Name: ptr("Uptime"), Unit: ptr("%"), Target: ptr(95.0)})
	if err != nil {
		t.Fatal(err)
	}
	if k.Achievement != nil || k.Status != "" {
		t.Errorf("a KPI with no reading has a status: %+v", k)
	}
	last, now := time.Now().AddDate(0, -1, -time.Now().Day()+1).Format("2006-01"), time.Now().Format("2006-01")
	for _, r := range []struct {
		period string
		value  float64
	}{{now, 95}, {last, 80}, {last, 90}} {
		if k, err = f.store.RecordKPIReading(ctx, k.ID, r.period, r.value, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(k.Readings) != 2 || k.Readings[0].Value != 90 || k.Readings[1].Value != 95 || k.Status != KPIMet {
		t.Errorf("want 90 then 95, met; got %+v", k)
	}
	if _, err := f.store.RecordKPIReading(ctx, k.ID, time.Now().AddDate(0, 2, 0).Format("2006-01"), 1, "", ""); !errors.Is(err, ErrBadInput) {
		t.Errorf("a future month: %v", err)
	}
	if k, err = f.store.UpdateKPI(ctx, k.ID, KPIInput{Active: ptr(false)}); err != nil || k.Active || k.Name != "Uptime" || len(k.Readings) != 2 {
		t.Errorf("retiring must keep the rest: %+v %v", k, err)
	}
	if _, err := f.store.CreateKPI(ctx, KPIInput{EmployeeNo: "NOBODY", Name: ptr("X"), Target: ptr(1.0)}); !errors.Is(err, ErrBadInput) {
		t.Errorf("unknown employee: %v", err)
	}
	if got, _ := f.store.ListKPIs(ctx, emp.EmployeeNo, []string{""}); len(got) != 0 {
		t.Error("a caller outside the scope sees KPIs")
	}
}

func TestApplicationRatingSourceAndGoingBack(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.store
	req, err := s.CreateRequisition(ctx, CreateRequisitionInput{Title: f.prefix})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.UpsertCandidate(ctx, "Pat Doe", strings.ToLower(f.prefix)+"@example.test", "", "Referral", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(ctx, `DELETE FROM erp_job_requisitions WHERE id = $1`, req.ID)
		_, _ = s.pool.Exec(ctx, `DELETE FROM erp_candidates WHERE id = $1`, c.ID)
	})
	for _, to := range []string{"pending_approval", "open"} {
		if _, err := s.SetRequisitionStatus(ctx, req.ID, to, ""); err != nil {
			t.Fatal(err)
		}
	}
	a, err := s.CreateApplication(ctx, req.ID, c.ID, "LinkedIn", ptr(4))
	if err != nil || a.Source != "LinkedIn" || a.Rating == nil || *a.Rating != 4 {
		t.Fatalf("created %+v %v", a, err)
	}
	if a, err = s.UpdateApplication(ctx, a.ID, ptr(0), nil); err != nil || a.Rating != nil || a.Source != "LinkedIn" {
		t.Errorf("0 clears the rating and leaves the source: %+v %v", a, err)
	}
	if a, err = s.UpdateApplication(ctx, a.ID, nil, ptr("Agency")); err != nil || a.Source != "Agency" {
		t.Errorf("source: %+v %v", a, err)
	}
	if _, err := s.UpdateApplication(ctx, a.ID, ptr(6), nil); !errors.Is(err, ErrBadInput) {
		t.Errorf("rating 6: %v", err)
	}
	for _, to := range []string{"screening", "interview", "screening"} {
		if a, err = s.AdvanceApplication(ctx, a.ID, to, "second look", ""); err != nil {
			t.Fatal(err)
		}
	}
	if a.Stage != "screening" || a.RejectionReason != "" {
		t.Errorf("a move that is not a rejection left a rejection reason: %+v", a)
	}
	events, _ := s.ListApplicationEvents(ctx, a.ID)
	if n := len(events); n != 4 || events[n-1].FromStage != "interview" || events[n-1].Note != "second look" {
		t.Errorf("events %+v", events)
	}
}

func TestPolicyChangeAsksEverybodyAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.store
	emp := f.newEmployee("POL", "")
	p, err := s.CreatePolicy(ctx, PolicyInput{Name: ptr(f.prefix), Body: ptr("Wear boots.")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(ctx, `DELETE FROM erp_policies WHERE id = $1`, p.ID) })
	waiting := func() bool {
		list, err := s.PoliciesToSign(ctx, emp.EmployeeNo)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range list {
			if x.ID == p.ID {
				return true
			}
		}
		return false
	}
	for i := 0; i < 2; i++ { // signing twice is harmless
		if err := s.SignPolicy(ctx, p.ID, 1, emp.EmployeeNo); err != nil {
			t.Fatal(err)
		}
	}
	if p, _ = s.GetPolicy(ctx, p.ID); p.SignedCount != 1 || waiting() {
		t.Errorf("after signing: %+v", p)
	}
	// A new version number is a correction, new words are a new policy.
	if p, err = s.UpdatePolicy(ctx, p.ID, PolicyInput{Version: ptr("1.1")}); err != nil || p.Revision != 1 || p.Version != "1.1" || waiting() {
		t.Errorf("version only: %+v %v", p, err)
	}
	if p, err = s.UpdatePolicy(ctx, p.ID, PolicyInput{Body: ptr("Wear boots and a hat.")}); err != nil || p.Revision != 2 || p.SignedCount != 0 || !waiting() {
		t.Errorf("new text: %+v %v", p, err)
	}
	if err := s.SignPolicy(ctx, p.ID, 1, emp.EmployeeNo); !errors.Is(err, ErrConflict) {
		t.Errorf("signing text that has changed: %v", err)
	}
	var signedText string
	if err := s.pool.QueryRow(ctx, `SELECT v.body FROM erp_policy_signatures g JOIN erp_policy_revisions v
		USING (policy_id, revision) WHERE g.policy_id = $1`, p.ID).Scan(&signedText); err != nil || signedText != "Wear boots." {
		t.Errorf("the words that were signed are gone: %q %v", signedText, err)
	}
	if _, err := s.CreatePolicy(ctx, PolicyInput{Name: ptr(f.prefix), Body: ptr("x")}); !errors.Is(err, ErrConflict) {
		t.Errorf("same name: %v", err)
	}
	if _, err := s.UpdatePolicy(ctx, p.ID, PolicyInput{DocumentURL: ptr("javascript:alert(1)")}); !errors.Is(err, ErrBadInput) {
		t.Errorf("unsafe link: %v", err)
	}
}

// reviewFixture is a shared review of E by M, with H in HR.
func reviewFixture(t *testing.T) (*fixture, *PerformanceReview, string, string, string) {
	f := newFixture(t)
	ctx := context.Background()
	s := f.store
	e, m, h := f.newEmployee("E", "").EmployeeNo, f.newEmployee("M", "").EmployeeNo, f.newEmployee("H", "").EmployeeNo
	cycle, err := s.CreateReviewCycle(ctx, CreateCycleInput{Code: f.prefix, PeriodStart: "2026-01-01", PeriodEnd: "2026-06-30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(ctx, `DELETE FROM erp_review_cycles WHERE id = $1`, cycle.ID) })
	if _, err := s.SetReviewCycleStatus(ctx, cycle.ID, "open"); err != nil {
		t.Fatal(err)
	}
	r, err := s.OpenReview(ctx, f.prefix, e, m)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []AdvanceReviewInput{{To: "manager_review"}, {To: "shared", OverallRating: ptr(4.0)}} {
		if r, err = s.AdvanceReview(ctx, r.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	return f, r, e, m, h
}

func TestReviewIsSignedByThreePeople(t *testing.T) {
	f, r, e, m, h := reviewFixture(t)
	ctx := context.Background()
	s := f.store
	waiting := func(no string) string {
		list, err := s.ReviewsToSign(ctx, no)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) == 0 {
			return ""
		}
		return list[0].Party
	}
	if waiting(m) != PartyManager || waiting(e) != "" {
		t.Error("the manager signs first")
	}
	if _, err := s.AdvanceReview(ctx, r.ID, AdvanceReviewInput{To: "acknowledged"}); !errors.Is(err, ErrBadInput) {
		t.Errorf("acknowledging without signing: %v", err)
	}
	if _, err := s.SignReview(ctx, r.ID, PartyManager, m, ""); err != nil {
		t.Fatal(err)
	}
	if waiting(m) != "" || waiting(e) != PartyEmployee {
		t.Error("then the employee")
	}

	// Sent back: what was signed no longer counts.
	for _, in := range []AdvanceReviewInput{{To: "manager_review"}, {To: "shared"}} {
		var err error
		if r, err = s.AdvanceReview(ctx, r.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.Signatures) != 0 || waiting(m) != PartyManager {
		t.Errorf("a signature outlived the review it was on: %+v", r.Signatures)
	}

	var err error
	before := r.UpdatedAt
	for _, g := range [][2]string{{PartyManager, m}, {PartyEmployee, e}, {PartyHR, h}} {
		if r, err = s.SignReview(ctx, r.ID, g[0], g[1], "noted"); err != nil {
			t.Fatalf("%s: %v", g[0], err)
		}
		// Apps only read a list again when this moves.
		if !r.UpdatedAt.After(before) {
			t.Errorf("signing as %s left updated_at alone", g[0])
		}
		before = r.UpdatedAt
	}
	if r.Status != "acknowledged" || r.AcknowledgedAt == nil || strings.Join(r.SignedParties, ",") != "manager,employee,hr" ||
		len(r.Signatures) != 3 || r.Signatures[2].Comment != "noted" {
		t.Errorf("signed review %+v", r)
	}
}

type fakeMailer struct {
	mu   sync.Mutex
	fail bool
	ids  map[string]bool
	body string
}

func (m *fakeMailer) PublishEmail(_ context.Context, id, _, _ string, vars map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("broker down")
	}
	m.ids[id] = true
	m.body = vars["Body"]
	return nil
}

func TestReminderGoesOncePerDayAndAFailureCanBeRetried(t *testing.T) {
	f, r, e, m, _ := reviewFixture(t)
	ctx := context.Background()
	s := f.store
	if _, err := s.pool.Exec(ctx, `UPDATE erp_employees SET email = 'm@example.test' WHERE employee_no = $1`, m); err != nil {
		t.Fatal(err)
	}
	mail := &fakeMailer{ids: map[string]bool{}, fail: true}
	send := func() ReminderResult {
		rem, err := s.ReviewReminder(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.SendReminder(ctx, mail, rem, "https://hr.example.test/me", "")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := send(); res != (ReminderResult{Failed: 1}) {
		t.Errorf("broker down: %+v", res)
	}
	mail.fail = false
	if res := send(); res != (ReminderResult{Sent: 1}) {
		t.Errorf("retry: %+v", res)
	}
	if res := send(); res != (ReminderResult{AlreadySent: 1}) || len(mail.ids) != 1 {
		t.Errorf("again the same day: %+v", res)
	}
	if !strings.Contains(mail.body, "waiting for your signature") || !strings.Contains(mail.body, "https://hr.example.test/me") {
		t.Errorf("body %q", mail.body)
	}
	// The employee has no email on file.
	rem, err := s.DocumentReminder(ctx, e, []string{"National ID"})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := s.SendReminder(ctx, mail, rem, "", ""); res != (ReminderResult{NoEmail: 1}) {
		t.Errorf("no email: %+v", res)
	}
	if _, err := s.DocumentReminder(ctx, e, nil); !errors.Is(err, ErrBadInput) {
		t.Errorf("nothing missing: %v", err)
	}
	if _, err := s.ReviewReminder(ctx, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown review: %v", err)
	}
}
