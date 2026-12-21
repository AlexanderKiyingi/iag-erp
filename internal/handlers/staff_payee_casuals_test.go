package handlers

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// casual adds a working casual worker at this test's own site and returns their worker_no.
func (d *desks) casual(name, mobile string) string {
	d.t.Helper()
	w := d.call(200, "hr", "POST", "/casuals", m{"name": name + " " + d.prefix, "job": "Picker", "site": d.prefix, "started_on": day(-10),
		"daily_rate": 15000, "mobile_money": mobile})
	return w["worker_no"].(string)
}

func (d *desks) casualFeed(after int, nos ...string) map[string]m {
	d.t.Helper()
	got := d.asService(200, "iag-finance", "GET", "/finance/staff-payees?after="+fmt.Sprint(after), nil)
	out := map[string]m{}
	for _, i := range got["items"].([]any) {
		for _, no := range nos {
			if i.(m)["employee_no"] == no {
				out[no] = i.(m)
			}
		}
	}
	return out
}

func TestCasualPayeeAccounts(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	a := d.casual("Alpha", "")
	path := "/casual-payee-accounts/" + a

	// Same rules as staff: the change permission enters, the answer is masked.
	d.call(403, "lead", "POST", path, m{})
	d.call(404, "clerk", "POST", "/casual-payee-accounts/NOPE-1", bank("12345678"))
	entered := d.call(200, "clerk", "POST", path, m{"method": "mobile_money", "provider": "mtn", "account_name": "Alpha", "account_number": "0771 234 567"})
	if entered["payee_kind"] != "casual" || entered["employee_no"] != a || entered["status"] != "pending" || entered["account_number"] != "****4567" {
		t.Fatalf("entered = %v", entered)
	}
	id := entered["id"].(string)
	d.call(409, "clerk", "POST", path, bank("98765432")) // one waits at a time
	if raw := d.raw(200, "lead", "GET", path); strings.Contains(raw, "0771234567") {
		t.Fatalf("the history leaked the number: %s", raw)
	}
	d.call(404, "lead", "GET", "/casual-payee-accounts/NOPE-1", nil)

	// Nothing waiting goes to Finance; the payee may not confirm; somebody else may.
	if len(d.casualFeed(0, a)) != 0 {
		t.Fatal("an unconfirmed set was sent")
	}
	d.sql(`UPDATE erp_casual_workers SET employee_id = (SELECT id FROM erp_employees WHERE employee_no = $2) WHERE worker_no = $1`, a, d.no("lead"))
	if got := d.call(409, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true}); !strings.Contains(got["error"].(string), "your own") {
		t.Fatalf("payee confirming: %v", got)
	}
	d.sql(`UPDATE erp_casual_workers SET employee_id = NULL WHERE worker_no = $1`, a)
	d.call(200, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true})
	sent := d.casualFeed(0, a)[a]
	if sent == nil || sent["payeeKind"] != "casual" || sent["account_number"] != "0771234567" || sent["active"] != true || sent["provider"] != "mtn" {
		t.Fatalf("feed = %v", sent)
	}
	// Staff items say so too.
	staffPath := "/employees/" + d.no("staff") + "/payee-accounts"
	st := d.call(200, "clerk", "POST", staffPath, bank("0123 4567 8901"))
	d.call(200, "lead", "POST", "/payee-accounts/"+st["id"].(string)+"/decide", m{"approve": true})
	if got := d.casualFeed(0, d.no("staff"))[d.no("staff")]; got == nil || got["payeeKind"] != "employee" {
		t.Fatalf("staff feed item = %v", got)
	}

	// A worker moved to a contract, or who left, is not entered here.
	b := d.casual("Bravo", "")
	d.sql(`UPDATE erp_casual_workers SET status = 'ended' WHERE worker_no = $1`, b)
	d.call(409, "clerk", "POST", "/casual-payee-accounts/"+b, bank("12345678"))
}

func TestCasualPayeeBatch(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	w := []string{d.casual("One", ""), d.casual("Two", ""), d.casual("Three", ""), d.casual("Four", "")}
	elsewhere := d.call(200, "hr", "POST", "/casuals", m{"name": "Far " + d.prefix, "job": "Picker", "site": "Gulu " + d.prefix, "started_on": day(-10), "daily_rate": 15000})["worker_no"].(string)
	entry := func(no, num string) m {
		return m{"worker_no": no, "method": "mobile_money", "provider": "airtel", "account_name": "Worker " + no, "account_number": num}
	}
	list := func(entries ...any) m { return m{"site": d.prefix, "note": "Season list", "entries": entries} }

	// All or nothing, and the worker is named.
	d.call(403, "lead", "POST", "/payee-batches", list(entry(w[0], "0751000001")))
	d.call(409, "clerk", "POST", "/payee-batches", m{"site": "", "entries": []any{entry(w[0], "0751000001")}})
	d.call(409, "clerk", "POST", "/payee-batches", list())
	for name, body := range map[string]m{
		"twice":      list(entry(w[0], "0751000001"), entry(w[0], "0751000002")),
		"unknown":    list(entry(w[0], "0751000001"), entry("NOPE-9", "0751000002")),
		"other site": list(entry(w[0], "0751000001"), entry(elsewhere, "0751000002")),
		"bad number": list(entry(w[0], "0751000001"), entry(w[1], "12")),
	} {
		if got := d.call(409, "clerk", "POST", "/payee-batches", body); got["error"] == nil {
			t.Fatalf("%s: %v", name, got)
		}
	}
	if n := len(d.call(200, "lead", "GET", "/payee-batches", nil)["items"].([]any)); n != 0 {
		// Other tests in this package may have left batches; none may be ours.
		for _, b := range d.call(200, "lead", "GET", "/payee-batches", nil)["items"].([]any) {
			if b.(m)["site"] == d.prefix {
				t.Fatalf("a refused list left a batch: %v", b)
			}
		}
	}
	if raw := d.raw(200, "lead", "GET", "/casual-payee-accounts/"+w[0]); strings.Contains(raw, "PAYEE-") {
		t.Fatalf("a refused list left details: %s", raw)
	}

	// A list of three.
	batch := d.call(200, "clerk", "POST", "/payee-batches", list(entry(w[0], "0751000001"), entry(w[1], "0751000002"), entry(w[2], "0751000003")))
	ref := batch["ref"].(string)
	if !strings.HasPrefix(ref, fmt.Sprintf("PYB-%d-", time.Now().Year())) || batch["status"] != "waiting" || batch["waiting"].(float64) != 3 || len(batch["items"].([]any)) != 3 {
		t.Fatalf("batch = %v", batch)
	}
	bid := batch["id"].(string)
	items := batch["items"].([]any)
	if items[0].(m)["batch_ref"] != ref || items[0].(m)["status"] != "pending" {
		t.Fatalf("entry = %v", items[0])
	}
	if raw := d.raw(200, "lead", "GET", "/payee-batches/"+bid); strings.Contains(raw, "0751000001") {
		t.Fatalf("the batch leaked a number: %s", raw)
	}
	// A worker with details waiting cannot be in another list.
	d.call(409, "clerk", "POST", "/payee-batches", list(entry(w[3], "0751000004"), entry(w[0], "0751000009")))

	// Neither the submitter, nor a payee in it, may look or decide.
	deskRoles["clerk"] = append(deskRoles["clerk"], "erp.confirm_payee_accounts")
	d.call(409, "clerk", "GET", "/payee-batches/"+bid+"/review", nil)
	d.call(409, "clerk", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true})
	deskRoles["clerk"] = deskRoles["clerk"][:2]
	d.call(403, "clerk", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true})
	d.sql(`UPDATE erp_casual_workers SET employee_id = (SELECT id FROM erp_employees WHERE employee_no = $2) WHERE worker_no = $1`, w[2], d.no("lead"))
	d.call(409, "lead", "GET", "/payee-batches/"+bid+"/review", nil)
	d.call(409, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true})
	d.sql(`UPDATE erp_casual_workers SET employee_id = NULL WHERE worker_no = $1`, w[2])

	// The confirmer sees every whole number, uncached, and confirms the list but one.
	review := d.call(200, "lead", "GET", "/payee-batches/"+bid+"/review", nil)
	if len(review["items"].([]any)) != 3 || review["items"].([]any)[0].(m)["account_number_full"] != "0751000001" {
		t.Fatalf("review = %v", review)
	}
	d.call(409, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": false}) // a reason is needed
	third := items[2].(m)["id"].(string)
	d.call(409, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true, "rejected": []any{m{"id": third}}})
	d.call(409, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true, "rejected": []any{m{"id": bid, "note": "x"}}})
	if got := d.casualFeed(0, w...); len(got) != 0 {
		t.Fatalf("sent before confirming: %v", got)
	}
	done := d.call(200, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true, "rejected": []any{m{"id": third, "note": "Number is the supervisor's"}}})
	if done["confirmed_now"].(float64) != 2 || done["rejected_now"].(float64) != 1 || done["status"] != "decided" || done["confirmed"].(float64) != 2 || done["rejected"].(float64) != 1 {
		t.Fatalf("decided = %v", done)
	}
	d.call(409, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true}) // nothing waiting now
	feed := d.casualFeed(0, w...)
	if len(feed) != 2 || feed[w[0]]["account_number"] != "0751000001" || feed[w[1]]["payeeKind"] != "casual" || feed[w[2]] != nil {
		t.Fatalf("feed = %v", feed)
	}

	// Sending the whole list back, and taking a list back.
	second := d.call(200, "clerk", "POST", "/payee-batches", list(entry(w[2], "0751000013"), entry(w[3], "0751000014")))
	d.call(403, "lead", "POST", "/payee-batches/"+second["id"].(string)+"/withdraw", nil)
	back := d.call(200, "lead", "POST", "/payee-batches/"+second["id"].(string)+"/decide", m{"approve": false, "note": "Wrong site sheet"})
	if back["rejected_now"].(float64) != 2 || back["confirmed_now"].(float64) != 0 {
		t.Fatalf("sent back = %v", back)
	}
	third2 := d.call(200, "clerk", "POST", "/payee-batches", list(entry(w[2], "0751000013")))
	if got := d.call(200, "clerk", "POST", "/payee-batches/"+third2["id"].(string)+"/withdraw", nil); got["status"] != "decided" || got["items"].([]any)[0].(m)["status"] != "withdrawn" {
		t.Fatalf("withdrawn = %v", got)
	}
	d.call(409, "clerk", "POST", "/payee-batches/"+third2["id"].(string)+"/withdraw", nil)
}

func TestCasualMobileMoneyImportIsPendingNeverConfirmed(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	mtn := d.casual("Mtn", "MTN 0771 234 567")
	airtel := d.casual("Airtel", "+256 751 234 567")
	junk := d.casual("Junk", "ask the supervisor")
	short := d.casual("Short", "0771")
	none := d.casual("None", "")
	done := d.casual("Done", "0772000000")
	d.call(200, "clerk", "POST", "/casual-payee-accounts/"+done, m{"method": "mobile_money", "provider": "mtn", "account_name": "Done", "account_number": "0772000000"})

	d.call(403, "lead", "POST", "/payee-batches/import-casual-mobile-money", m{"site": d.prefix})
	res := d.call(200, "clerk", "POST", "/payee-batches/import-casual-mobile-money", m{"site": d.prefix})
	if res["imported"].(float64) != 2 || res["batch"] == "" || len(res["skipped"].([]any)) != 2 {
		t.Fatalf("import = %v", res)
	}
	skipped := map[any]bool{}
	for _, s := range res["skipped"].([]any) {
		skipped[s.(m)["worker_no"]] = true
	}
	if !skipped[junk] || !skipped[short] || skipped[none] || skipped[done] {
		t.Fatalf("skipped = %v", res["skipped"])
	}
	// Nothing is confirmed, nothing is sent, and a second run finds nothing new.
	if got := d.casualFeed(0, mtn, airtel); len(got) != 0 {
		t.Fatalf("import sent: %v", got)
	}
	if again := d.call(200, "clerk", "POST", "/payee-batches/import-casual-mobile-money", m{"site": d.prefix}); again["imported"].(float64) != 0 || again["batch"] != "" {
		t.Fatalf("second import = %v", again)
	}
	for _, no := range []string{mtn, airtel} {
		h := d.call(200, "lead", "GET", "/casual-payee-accounts/"+no, nil)["items"].([]any)
		if len(h) != 1 || h[0].(m)["status"] != "pending" || !strings.HasPrefix(h[0].(m)["batch_ref"].(string), "PYB-") {
			t.Fatalf("%s: %v", no, h)
		}
	}
	// The importer cannot confirm what they imported; somebody else can.
	b := d.call(200, "lead", "GET", "/casual-payee-accounts/"+mtn, nil)["items"].([]any)[0].(m)
	deskRoles["clerk"] = append(deskRoles["clerk"], "erp.confirm_payee_accounts")
	d.call(409, "clerk", "POST", "/payee-accounts/"+b["id"].(string)+"/decide", m{"approve": true})
	deskRoles["clerk"] = deskRoles["clerk"][:2]
	review := d.call(200, "lead", "GET", "/payee-accounts/"+b["id"].(string)+"/review", nil)
	if review["account_number_full"] != "0771234567" || review["provider"] != "mtn" {
		t.Fatalf("review = %v", review)
	}
	d.call(200, "lead", "POST", "/payee-accounts/"+b["id"].(string)+"/decide", m{"approve": true})
	if got := d.casualFeed(0, mtn)[mtn]; got == nil || got["account_number"] != "0771234567" {
		t.Fatalf("feed = %v", got)
	}
}
