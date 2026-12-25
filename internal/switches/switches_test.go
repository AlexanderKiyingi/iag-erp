package switches

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"iag-erp/backend/internal/migrate"
)

func TestNormalize(t *testing.T) {
	for _, c := range []struct {
		key, in, want string
		bad           bool
	}{
		{KeyPayroll, "On", "true", false},
		{KeyPayroll, "false", "false", false},
		{KeyPayroll, "maybe", "", true},
		{KeyWorkWeek, " 5,1, 2,3,4,4 ", "1,2,3,4,5", false},
		{KeyWorkWeek, "1,8", "", true},
		{KeyWorkWeek, "", "", true},
		{KeyLeaveBasis, "Accrual", "accrual", false},
		{KeyLeaveBasis, "monthly", "", true},
		{KeyHRDepartment, " hr-ops ", "HR-OPS", false},
		{KeyHRDepartment, "H R", "", true},
		{KeyRosterInterval, "30m", "30m0s", false},
		{KeyRosterInterval, "20", "20m0s", false},
		{KeyRosterInterval, "10s", "", true},
		{KeyRosterInterval, "48h", "", true},
	} {
		d, _ := Find(c.key)
		got, err := d.Normalize(c.in)
		if c.bad != (err != nil) || got != c.want {
			t.Errorf("%s %q = %q, %v; want %q (bad %v)", c.key, c.in, got, err, c.want, c.bad)
		}
	}
	if _, ok := Find("KAFKA_BROKERS"); ok {
		t.Fatal("plumbing must not be editable")
	}
}

var (
	poolOnce sync.Once
	testPool *pgxpool.Pool
	poolErr  error
)

// newService is a Service on TEST_DATABASE_URL with no saved switches.
func newService(t *testing.T, base map[string]string) (*Service, context.Context) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	poolOnce.Do(func() {
		if testPool, poolErr = pgxpool.New(ctx, dsn); poolErr == nil {
			poolErr = migrate.Up(ctx, testPool)
		}
	})
	if poolErr != nil {
		t.Fatalf("test database: %v", poolErr)
	}
	for _, q := range []string{`DELETE FROM erp_service_setting_changes`, `DELETE FROM erp_service_settings`} {
		if _, err := testPool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s := New(testPool, base)
	if err := s.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	return s, ctx
}

var (
	hr       = Actor{ID: "u-hr", Name: "HR Officer", HR: true}
	finance  = Actor{ID: "u-fin", Name: "Finance Lead", Finance: true}
	director = Actor{ID: "u-dir", Name: "Director", Director: true}
)

func refusal(err error) string {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Reason
	}
	return ""
}

func TestOrdinarySwitchAppliesAtOnceAndResets(t *testing.T) {
	s, ctx := newService(t, map[string]string{KeyWorkWeek: "1,2,3,4,5"})
	calls := 0
	s.OnChange(func() { calls++ })

	out, err := s.Set(ctx, hr, KeyWorkWeek, "1,2,3,4,5,6", "", "0")
	if err != nil || !out.Applied {
		t.Fatalf("set = %+v, %v; want applied", out, err)
	}
	if s.Value(KeyWorkWeek) != "1,2,3,4,5,6" || calls != 1 {
		t.Fatalf("value %q after %d hook calls, want the saved week applied once", s.Value(KeyWorkWeek), calls)
	}
	if src, saved := s.Source(KeyWorkWeek); src != "saved" || saved.SavedByName != "HR Officer" {
		t.Fatalf("source = %s %+v", src, saved)
	}
	// A stale revision is refused, so two people never overwrite each other.
	if _, err := s.Set(ctx, hr, KeyWorkWeek, "1,2,3", "", "0"); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale revision: err = %v, want ErrRevision", err)
	}
	if _, err := s.Set(ctx, hr, KeyWorkWeek, "1,2,3,4,5,6", "", s.Revision(KeyWorkWeek)); refusal(err) == "" {
		t.Fatalf("same value again: err = %v, want a refusal", err)
	}
	if _, err := s.Reset(ctx, hr, KeyWorkWeek, "", s.Revision(KeyWorkWeek)); err != nil {
		t.Fatal(err)
	}
	if src, _ := s.Source(KeyWorkWeek); src == "saved" || s.Value(KeyWorkWeek) != "1,2,3,4,5" {
		t.Fatalf("after reset: %s %q, want the Railway value", src, s.Value(KeyWorkWeek))
	}
	hist, _ := s.History(ctx, "", KeyWorkWeek, 0)
	if len(hist) != 2 || hist[0].Action != "reset" || hist[1].Status != "applied" {
		t.Fatalf("history = %+v", hist)
	}
	if _, err := s.Set(ctx, Actor{ID: "x"}, KeyWorkWeek, "1", "", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("without HR: err = %v, want ErrForbidden", err)
	}
}

func TestCriticalOnWaitsForTheRightDeskOffAppliesAtOnce(t *testing.T) {
	s, ctx := newService(t, map[string]string{KeyScope: "false"})
	if _, err := s.Set(ctx, hr, KeyScope, "true", "", ""); refusal(err) == "" {
		t.Fatalf("no reason: err = %v, want a refusal", err)
	}
	out, err := s.Set(ctx, hr, KeyScope, "true", "Groups granted view-all", "")
	if err != nil || out.Applied || out.Change.Status != "pending" || out.Change.ConfirmDesk != "Director" {
		t.Fatalf("propose = %+v, %v; want pending for the Director", out, err)
	}
	if s.Bool(KeyScope) {
		t.Fatal("applied before anyone confirmed it")
	}
	if _, err := s.Decide(ctx, finance, out.Change.ID, true, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Finance confirming a Director switch: err = %v, want ErrForbidden", err)
	}
	self := Actor{ID: hr.ID, Name: hr.Name, Director: true}
	if _, err := s.Decide(ctx, self, out.Change.ID, true, ""); refusal(err) == "" {
		t.Fatalf("own change: err = %v, want a refusal", err)
	}
	if _, err := s.Decide(ctx, director, out.Change.ID, false, ""); refusal(err) == "" {
		t.Fatalf("reject without a note: err = %v, want a refusal", err)
	}
	ch, err := s.Decide(ctx, director, out.Change.ID, true, "")
	if err != nil || ch.Status != "approved" || !s.Bool(KeyScope) {
		t.Fatalf("confirm = %+v, %v (on=%v); want approved and applied", ch, err, s.Bool(KeyScope))
	}
	if _, saved := s.Source(KeyScope); saved == nil || saved.SavedByName != "HR Officer" {
		t.Fatalf("saved = %+v, want it recorded as HR's change", saved)
	}
	// Off is the safe direction: at once, with a reason.
	off, err := s.Set(ctx, hr, KeyScope, "false", "Rolling back", s.Revision(KeyScope))
	if err != nil || !off.Applied || s.Bool(KeyScope) {
		t.Fatalf("off = %+v, %v; want applied at once", off, err)
	}
}

func TestResetThatTurnsOnNeedsConfirmation(t *testing.T) {
	// Railway has payroll on; HR switched it off in the app. Handing it back to
	// Railway would switch it on, so Finance confirms.
	s, ctx := newService(t, map[string]string{KeyPayroll: "true"})
	if _, err := s.Set(ctx, hr, KeyPayroll, "false", "Waiting for Finance to confirm PAYE", ""); err != nil {
		t.Fatal(err)
	}
	if s.Bool(KeyPayroll) {
		t.Fatal("payroll still on")
	}
	s.SetPayrollBlockers(func(context.Context) ([]string, error) {
		return []string{"Finance has not chosen the PAYE table in force"}, nil
	})
	_, err := s.Reset(ctx, hr, KeyPayroll, "Back to Railway", s.Revision(KeyPayroll))
	if !strings.Contains(refusal(err), "PAYE table") {
		t.Fatalf("reset with a blocker: err = %v, want the blocker named", err)
	}
	s.SetPayrollBlockers(func(context.Context) ([]string, error) { return nil, nil })
	out, err := s.Reset(ctx, hr, KeyPayroll, "Back to Railway", s.Revision(KeyPayroll))
	if err != nil || out.Applied || out.Change.ConfirmDesk != "Finance" || out.Change.NewValue != nil {
		t.Fatalf("reset = %+v, %v; want a pending reset for Finance", out, err)
	}
	pending, _ := s.Pending(ctx, hr.ID)
	if len(pending) != 1 || !pending[0].ProposedByMe {
		t.Fatalf("pending = %+v", pending)
	}
	if _, err := s.Decide(ctx, finance, out.Change.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	if src, _ := s.Source(KeyPayroll); src == "saved" || !s.Bool(KeyPayroll) {
		t.Fatalf("after Finance confirmed: %s on=%v, want the Railway value (on)", src, s.Bool(KeyPayroll))
	}
}

func TestAnotherCopyPicksUpTheChange(t *testing.T) {
	s, ctx := newService(t, map[string]string{KeyLeaveBasis: "entitlement"})
	other := New(testPool, map[string]string{KeyLeaveBasis: "entitlement"})
	if err := other.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 4)
	other.OnChange(func() { seen <- other.Value(KeyLeaveBasis) })
	if _, err := s.Set(ctx, hr, KeyLeaveBasis, "accrual", "", ""); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go other.Run(runCtx, 20*time.Millisecond)
	select {
	case v := <-seen:
		if v != "accrual" {
			t.Fatalf("other copy saw %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the other copy never picked up the change")
	}
}

func TestNewProposalReplacesTheOneWaiting(t *testing.T) {
	s, ctx := newService(t, map[string]string{KeyStaffPayments: "false"})
	first, err := s.Set(ctx, hr, KeyStaffPayments, "true", "Finance ready", "")
	if err != nil {
		t.Fatal(err)
	}
	// Switching off (already off, but saving pins it) replaces the proposal.
	if _, err := s.Set(ctx, hr, KeyStaffPayments, "false", "Not yet", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, finance, first.Change.ID, true, ""); refusal(err) == "" {
		t.Fatalf("deciding a replaced change: err = %v, want a refusal", err)
	}
	if s.Bool(KeyStaffPayments) {
		t.Fatal("a replaced proposal was applied")
	}
}
