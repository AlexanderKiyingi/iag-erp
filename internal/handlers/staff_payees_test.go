package handlers

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// raw is a request's whole body, to check what it must not contain.
func (d *desks) raw(want int, who, method, path string) string {
	d.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "test", "aud": []string{"iag.erp"}, "sub": d.sub(who).String(),
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "email": strings.ToLower(d.no(who)) + "@example.test",
		"principal_type": "user", "permissions": deskRoles[who]})
	token.Header["kid"] = "k"
	signed, err := token.SignedString(d.key)
	if err != nil {
		d.t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/api/v1"+path, nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	w := httptest.NewRecorder()
	d.router.ServeHTTP(w, req)
	if w.Code != want {
		d.t.Fatalf("%s %s %s: got %d, want %d: %s", who, method, path, w.Code, want, w.Body)
	}
	return w.Body.String()
}

func (d *desks) feed(after int) []any {
	d.t.Helper()
	got := d.asService(200, "iag-finance", "GET", "/finance/staff-payees?after="+strconv.Itoa(after), nil)
	// The feed is every person's: keep this test's people.
	mine := []any{}
	for _, i := range got["items"].([]any) {
		if strings.HasPrefix(i.(m)["employee_no"].(string), d.prefix) {
			mine = append(mine, i)
		}
	}
	return mine
}

func bank(number string) m {
	return m{"method": "bank", "bank_name": "Stanbic Bank", "branch": "Kampala Road", "account_name": "Test Staff", "account_number": number}
}

func TestStaffPayeeAccounts(t *testing.T) {
	d := newDesks(t)
	staffPath := "/employees/" + d.no("staff") + "/payee-accounts"

	// Entering needs the change permission; the answer shows the last four only.
	d.call(403, "lead", "POST", staffPath, bank("0123 4567 8901"))
	d.call(403, "staff", "GET", staffPath, nil)
	entered := d.call(200, "clerk", "POST", staffPath, bank("0123 4567 8901"))
	if entered["status"] != "pending" || entered["account_number"] != "****8901" || entered["account_last4"] != "8901" ||
		!strings.HasPrefix(entered["ref"].(string), "PAYEE-") || entered["entered_by"] != d.no("clerk") {
		t.Fatalf("entered = %v", entered)
	}
	id := entered["id"].(string)
	// One change waits at a time.
	d.call(409, "clerk", "POST", staffPath, bank("9999 8888 7777"))
	// No HR answer carries the whole number: not the list, not the person's page.
	for _, path := range []string{staffPath, "/payee-accounts?status=pending"} {
		if raw := d.raw(200, "lead", "GET", path); strings.Contains(raw, "012345678901") || strings.Contains(raw, "0123 4567") {
			t.Fatalf("%s leaked the number: %s", path, raw)
		}
	}
	if raw := d.raw(200, "clerk", "GET", staffPath); strings.Contains(raw, "012345678901") {
		t.Fatalf("the clerk's own list leaked the number: %s", raw)
	}

	// Whoever entered them cannot confirm or look at the whole number, even
	// holding the permission; the payee cannot confirm their own.
	d.sql(`UPDATE erp_employees SET user_id = $2 WHERE employee_no = $1`, d.no("lead"), d.sub("lead"))
	d.call(403, "clerk", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true})
	d.call(403, "clerk", "GET", "/payee-accounts/"+id+"/review", nil)
	own := d.call(200, "clerk", "POST", "/employees/"+d.no("lead")+"/payee-accounts", m{"method": "mobile_money", "provider": "mtn", "account_name": "Lead Test", "account_number": "+256 771 234 567"})
	if own["account_number"] != "****4567" || own["bank_name"] != "MTN Mobile Money" {
		t.Fatalf("wallet = %v", own)
	}
	if got := d.call(409, "lead", "POST", "/payee-accounts/"+own["id"].(string)+"/decide", m{"approve": true}); !strings.Contains(got["error"].(string), "your own") {
		t.Fatalf("own details: %v", got)
	}
	d.call(409, "lead", "GET", "/payee-accounts/"+own["id"].(string)+"/review", nil)
	// The same person entering and confirming is refused: give the clerk the confirm grant too.
	deskRoles["clerk"] = append(deskRoles["clerk"], "erp.confirm_payee_accounts")
	defer func() { deskRoles["clerk"] = deskRoles["clerk"][:2] }()
	if got := d.call(409, "clerk", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true}); !strings.Contains(got["error"].(string), "other than who entered") {
		t.Fatalf("same person: %v", got)
	}
	d.call(409, "clerk", "GET", "/payee-accounts/"+id+"/review", nil)
	deskRoles["clerk"] = deskRoles["clerk"][:2]

	// Nothing waiting goes to Finance, with the switch on or off.
	if n := len(d.feed(0)); n != 0 {
		t.Fatalf("feed before the switch has %d", n)
	}
	d.st.SetStaffPayeeSync(true)
	if n := len(d.feed(0)); n != 0 {
		t.Fatalf("an unconfirmed set was sent: %d", n)
	}
	// Only Finance's own sign-in reads the feed.
	d.call(403, "lead", "GET", "/finance/staff-payees", nil)
	d.asService(403, "iag-procurement", "GET", "/finance/staff-payees", nil)

	// The confirmer sees the whole number, once refused it to others, and it is not cached.
	review := d.call(200, "lead", "GET", "/payee-accounts/"+id+"/review", nil)
	if review["account_number_full"] != "012345678901" || review["account_number"] != "****8901" {
		t.Fatalf("review = %v", review)
	}
	// Sending it back needs a reason and sends nothing.
	d.call(409, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": false})
	d.call(403, "staff", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true})
	confirmed := d.call(200, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true})
	if confirmed["status"] != "confirmed" || confirmed["decided_by"] != d.no("lead") {
		t.Fatalf("confirmed = %v", confirmed)
	}
	d.call(409, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true}) // decided once
	items := d.feed(0)
	var sent m
	for _, i := range items {
		if i.(m)["employee_no"] == d.no("staff") {
			sent = i.(m)
		}
	}
	if len(items) != 1 || sent == nil || sent["account_number"] != "012345678901" || sent["active"] != true || sent["bank_name"] != "Stanbic Bank" {
		t.Fatalf("feed = %v", items)
	}
	first := int(sent["seq"].(float64))
	if len(d.feed(first)) != 0 {
		t.Fatal("the feed repeats what was read")
	}

	// Switch off: nothing leaves, though HR can still keep details.
	d.st.SetStaffPayeeSync(false)
	if got := d.asService(200, "iag-finance", "GET", "/finance/staff-payees", nil); got["enabled"] != false || len(got["items"].([]any)) != 0 {
		t.Fatalf("feed with the switch off = %v", got)
	}
	d.st.SetStaffPayeeSync(true)

	// A change is a new row. Finance keeps the old details until the new are
	// confirmed, then hears only the new; the old stay in the history, superseded.
	next := d.call(200, "clerk", "POST", staffPath, m{"method": "mobile_money", "provider": "airtel", "account_name": "Test Staff", "account_number": "0751234567"})
	if len(d.feed(first)) != 0 {
		t.Fatal("a change was sent before it was confirmed")
	}
	d.call(409, "lead", "POST", "/payee-accounts/"+next["id"].(string)+"/decide", m{"approve": false}) // reason needed
	d.call(200, "lead", "POST", "/payee-accounts/"+next["id"].(string)+"/decide", m{"approve": true})
	again := d.feed(first)
	if len(again) != 1 || again[0].(m)["account_number"] != "0751234567" || again[0].(m)["provider"] != "airtel" || again[0].(m)["seq"].(float64) <= float64(first) {
		t.Fatalf("after the change: %v", again)
	}
	history := d.call(200, "clerk", "GET", staffPath, nil)["items"].([]any)
	statuses := map[any]int{}
	for _, h := range history {
		statuses[h.(m)["status"]]++
	}
	if len(history) != 2 || statuses["superseded"] != 1 || statuses["confirmed"] != 1 {
		t.Fatalf("history = %v", history)
	}

	// Turned down with a reason, then withdrawn, change nothing for Finance.
	bad := d.call(200, "clerk", "POST", staffPath, bank("5555 6666 7777"))
	d.call(200, "lead", "POST", "/payee-accounts/"+bad["id"].(string)+"/decide", m{"approve": false, "note": "The bank name is wrong"})
	gone := d.call(200, "clerk", "POST", staffPath, bank("5555 6666 7778"))
	d.call(403, "lead", "POST", "/payee-accounts/"+gone["id"].(string)+"/withdraw", nil)
	if got := d.call(200, "clerk", "POST", "/payee-accounts/"+gone["id"].(string)+"/withdraw", nil); got["status"] != "withdrawn" {
		t.Fatalf("withdrawn = %v", got)
	}
	if n := len(d.feed(int(again[0].(m)["seq"].(float64)))); n != 0 {
		t.Fatalf("a rejected or withdrawn set was sent: %d", n)
	}

	// The backfill offers every confirmed set again, under new numbers.
	d.call(403, "clerk", "POST", "/payee-accounts/resend", nil)
	if got := d.call(200, "lead", "POST", "/payee-accounts/resend", nil); got["resent"].(float64) < 1 {
		t.Fatalf("resend = %v", got)
	}
	if n := len(d.feed(int(again[0].(m)["seq"].(float64)))); n < 1 {
		t.Fatalf("resend sent %d", n)
	}

	// Retiring tells Finance the person has nowhere to be paid.
	current := again[0].(m)["ref"].(string)
	var currentID string
	for _, h := range d.call(200, "clerk", "GET", staffPath, nil)["items"].([]any) {
		if h.(m)["ref"] == current {
			currentID = h.(m)["id"].(string)
		}
	}
	d.call(409, "clerk", "POST", "/payee-accounts/"+currentID+"/retire", m{})
	d.call(200, "clerk", "POST", "/payee-accounts/"+currentID+"/retire", m{"note": "Account closed"})
	last := d.feed(0)
	var retired m
	for _, i := range last {
		if i.(m)["employee_no"] == d.no("staff") {
			retired = i.(m)
		}
	}
	if retired == nil || retired["active"] != false {
		t.Fatalf("after retiring: %v", last)
	}
}

func TestStaffPayeeInputIsChecked(t *testing.T) {
	d := newDesks(t)
	path := "/employees/" + d.no("staff") + "/payee-accounts"
	for name, body := range map[string]m{
		"no method":           {"account_name": "A", "account_number": "12345678"},
		"bank without a bank": {"method": "bank", "account_name": "A", "account_number": "12345678"},
		"short account":       {"method": "bank", "bank_name": "Stanbic", "account_name": "A", "account_number": "12"},
		"no account name":     {"method": "bank", "bank_name": "Stanbic", "account_number": "12345678"},
		"unknown provider":    {"method": "mobile_money", "provider": "zed", "account_name": "A", "account_number": "0771234567"},
		"short phone":         {"method": "mobile_money", "provider": "mtn", "account_name": "A", "account_number": "0771"},
		"bad swift":           {"method": "bank", "bank_name": "Stanbic", "account_name": "A", "account_number": "12345678", "swift_bic": "ABC"},
	} {
		if got := d.call(409, "clerk", "POST", path, body); got["error"] == nil {
			t.Fatalf("%s: %v", name, got)
		}
	}
	d.call(404, "clerk", "POST", "/employees/NOBODY-1/payee-accounts", bank("12345678"))
}
