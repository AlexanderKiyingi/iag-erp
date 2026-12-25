package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

type requestMailer struct {
	mu   sync.Mutex
	sent []string // eventID|recipient|template|Title|Href
}

func (m *requestMailer) PublishEmail(_ context.Context, id, to, tpl string, vars map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, id+"|"+to+"|"+tpl+"|"+vars["Title"]+"|"+vars["Href"])
	return nil
}

func validRequestEmail() RequestEmailInput {
	return RequestEmailInput{
		Entity:     "leave-requests",
		RecordID:   uuid.NewString(),
		Event:      "submitted",
		Recipients: []string{"HR@Company.test", "hr@company.test", " gm@company.test "},
		Subject:    "Leave request LV-1 is waiting for you",
		Text:       "Annual leave, 2 days.",
		Href:       "https://hr.example/leave",
	}
}

func TestCleanRequestEmail(t *testing.T) {
	got, err := cleanRequestEmail(validRequestEmail(), "https://hr.example")
	if err != nil {
		t.Fatalf("valid message refused: %v", err)
	}
	if strings.Join(got.Recipients, ",") != "hr@company.test,gm@company.test" {
		t.Fatalf("recipients = %v, want lower-cased without the repeat", got.Recipients)
	}
	if got.Href != "https://hr.example/leave" {
		t.Fatalf("href = %q, want the app link kept", got.Href)
	}

	for name, change := range map[string]func(*RequestEmailInput){
		"unknown entity":  func(in *RequestEmailInput) { in.Entity = "disciplinary-cases" },
		"bad record id":   func(in *RequestEmailInput) { in.RecordID = "LV-1" },
		"unknown event":   func(in *RequestEmailInput) { in.Event = "deleted" },
		"no subject":      func(in *RequestEmailInput) { in.Subject = " " },
		"header in title": func(in *RequestEmailInput) { in.Subject = "Hi\r\nBcc: x@y.test" },
		"no text":         func(in *RequestEmailInput) { in.Text = "" },
		"long text":       func(in *RequestEmailInput) { in.Text = strings.Repeat("a", RequestEmailMaxText+1) },
		"no recipients":   func(in *RequestEmailInput) { in.Recipients = nil },
		"named address":   func(in *RequestEmailInput) { in.Recipients = []string{"HR <hr@company.test>"} },
		"not an address":  func(in *RequestEmailInput) { in.Recipients = []string{"hr"} },
		"too many people": func(in *RequestEmailInput) { in.Recipients = manyAddresses(RequestEmailMaxRecipients + 1) },
	} {
		in := validRequestEmail()
		change(&in)
		if _, err := cleanRequestEmail(in, "https://hr.example"); !errors.Is(err, ErrBadInput) {
			t.Errorf("%s: err = %v, want ErrBadInput", name, err)
		}
	}

	for _, href := range []string{"https://elsewhere.example/leave", "https://hr.example.evil/x", "https://hr.example/a b"} {
		in := validRequestEmail()
		in.Href = href
		got, err := cleanRequestEmail(in, "https://hr.example")
		if err != nil || got.Href != "" {
			t.Errorf("href %q: kept %q (err %v), want it dropped", href, got.Href, err)
		}
	}
	got, _ = cleanRequestEmail(validRequestEmail(), "")
	if got.Href != "" {
		t.Errorf("href kept with no app address configured: %q", got.Href)
	}
}

func manyAddresses(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "p" + uuid.NewString()[:8] + "@company.test"
	}
	return out
}

func TestSplitCompanyAddresses(t *testing.T) {
	staff := map[string]bool{"amina@company.test": true, "okello@gmail.com": true}
	allowed, refused := splitCompanyAddresses(
		[]string{"amina@company.test", "ceo@company.test", "okello@gmail.com", "someone@gmail.com", "x@other.test"}, staff)
	if strings.Join(allowed, ",") != "amina@company.test,ceo@company.test,okello@gmail.com" {
		t.Fatalf("allowed = %v", allowed)
	}
	if strings.Join(refused, ",") != "someone@gmail.com,x@other.test" {
		t.Fatalf("refused = %v: a public domain is never the company's", refused)
	}
}

func TestSendRequestEmails(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	emp := f.newEmployee("REQMAIL", "")
	domain := strings.ToLower(f.prefix) + ".example.test"
	if _, err := f.store.pool.Exec(ctx, `UPDATE erp_employees SET email = $2 WHERE employee_no = $1`,
		emp.EmployeeNo, "Amina@"+domain); err != nil {
		t.Fatal(err)
	}
	lr, err := f.store.CreateLeaveRequest(ctx, CreateLeaveRequestInput{
		EmployeeNo: emp.EmployeeNo, LeaveTypeCode: "ANNUAL",
		StartsOn: "2026-09-07", EndsOn: "2026-09-08", Reason: "request email fixture",
	})
	if err != nil {
		t.Fatalf("create leave request: %v", err)
	}

	in := RequestEmailInput{
		Entity: "leave-requests", RecordID: lr.ID.String(), Event: "rejected",
		Recipients: []string{"amina@" + domain, "hr@" + domain, "stranger@elsewhere.test"},
		Subject:    "Leave request declined", Text: "Not this week.",
	}
	m := &requestMailer{}
	res, err := f.store.SendRequestEmails(ctx, m, "", in)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if res.Queued != 2 || res.Failed != 0 || strings.Join(res.Refused, ",") != "stranger@elsewhere.test" {
		t.Fatalf("result = %+v, want 2 queued and the stranger refused", res)
	}
	for _, s := range m.sent {
		if !strings.Contains(s, "|approval.decision|Leave request declined|") {
			t.Fatalf("sent %q, want the decision template and the subject as Title", s)
		}
	}
	// A retry makes the same event ids, so the notifications service sends once.
	m2 := &requestMailer{}
	if _, err := f.store.SendRequestEmails(ctx, m2, "", in); err != nil {
		t.Fatal(err)
	}
	if strings.Join(m.sent, "\n") != strings.Join(m2.sent, "\n") {
		t.Fatalf("retry gave different events:\n%v\n%v", m.sent, m2.sent)
	}

	in.Recipients = []string{"stranger@elsewhere.test"}
	if _, err := f.store.SendRequestEmails(ctx, &requestMailer{}, "", in); !errors.Is(err, ErrConflict) {
		t.Fatalf("only outside addresses: err = %v, want ErrConflict", err)
	}
	in.Recipients = []string{"amina@" + domain}
	in.RecordID = uuid.NewString()
	if _, err := f.store.SendRequestEmails(ctx, &requestMailer{}, "", in); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing record: err = %v, want ErrNotFound", err)
	}
}

func TestContactAddresses(t *testing.T) {
	list := `[{"email":" GM@Company.test ","active":"Yes"},{"email":"old@company.test","active":"No"},` +
		`{"email":"HR <hr@company.test>"},{"email":""},{"email":"ceo@company.test"}]`
	want := "gm@company.test,ceo@company.test"
	if got := strings.Join(contactAddresses([]byte(list)), ","); got != want {
		t.Fatalf("contacts = %q, want %q (inactive, named and blank rows dropped)", got, want)
	}
	if got := strings.Join(contactAddresses([]byte(`{"value":`+list+`}`)), ","); got != want {
		t.Fatalf("wrapped contacts = %q, want %q", got, want)
	}
	if got := contactAddresses([]byte(`"not a list"`)); len(got) != 0 {
		t.Fatalf("junk = %v, want none", got)
	}
}

// Staff records in production carry no email addresses, so without HR's list
// every address was refused.
func TestSendRequestEmailsTrustsHRContacts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	var before []byte
	_ = pool.QueryRow(ctx, `SELECT value FROM erp_app_settings WHERE name = 'request-email-contacts'`).Scan(&before)
	t.Cleanup(func() {
		if before == nil {
			_, _ = pool.Exec(context.Background(), `DELETE FROM erp_app_settings WHERE name = 'request-email-contacts'`)
		} else {
			_, _ = pool.Exec(context.Background(), `UPDATE erp_app_settings SET value = $1 WHERE name = 'request-email-contacts'`, before)
		}
	})
	emp := f.newEmployee("CONTACTS", "")
	lr, err := f.store.CreateLeaveRequest(ctx, CreateLeaveRequestInput{
		EmployeeNo: emp.EmployeeNo, LeaveTypeCode: "ANNUAL",
		StartsOn: "2026-09-14", EndsOn: "2026-09-14", Reason: "contacts fixture",
	})
	if err != nil {
		t.Fatalf("create leave request: %v", err)
	}
	domain := strings.ToLower(f.prefix) + "-hq.example.test"
	in := RequestEmailInput{
		Entity: "leave-requests", RecordID: lr.ID.String(), Event: "submitted",
		Recipients: []string{"gm@" + domain, "hr.officer@" + domain, "someone@gmail.com"},
		Subject:    "Leave request waiting", Text: "Please decide.",
	}
	if _, err := f.store.SendRequestEmails(ctx, &requestMailer{}, "", in); !errors.Is(err, ErrConflict) {
		t.Fatalf("before HR lists anyone: err = %v, want ErrConflict", err)
	}
	contacts := `[{"id":"1","role":"General Manager","name":"GM","email":"gm@` + domain + `","active":"Yes"}]`
	if _, err := f.store.PutAppSetting(ctx, "request-email-contacts", []byte(contacts), "", "test"); err != nil {
		t.Fatalf("save contacts: %v", err)
	}
	res, err := f.store.SendRequestEmails(ctx, &requestMailer{}, "", in)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if res.Queued != 2 || strings.Join(res.Refused, ",") != "someone@gmail.com" {
		t.Fatalf("result = %+v, want the listed GM and their domain queued, gmail refused", res)
	}
}
