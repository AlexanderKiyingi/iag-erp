package handlers

import (
	"crypto/rand"
	"math/big"
	"strings"
	"testing"

	"iag-erp/backend/internal/payeecrypto"
)

// uniqueWallet is a mobile-money number no other test uses: the database is
// shared by the package, and a number held twice is now flagged.
func uniqueWallet(t *testing.T) string {
	t.Helper()
	n, err := rand.Int(rand.Reader, big.NewInt(100000000))
	if err != nil {
		t.Fatal(err)
	}
	s := n.String()
	return "07" + strings.Repeat("0", 8-len(s)) + s
}

func wallet(num, name string) m {
	return m{"method": "mobile_money", "provider": "mtn", "account_name": name, "account_number": num}
}

func (d *desks) eventCount(action string, ref string) int {
	d.t.Helper()
	var n int
	if err := d.pool.QueryRow(d.ctx, `SELECT COUNT(*) FROM erp_staff_payee_events e JOIN erp_staff_payee_accounts a ON a.id = e.account_id
		WHERE e.action = $1 AND a.ref = $2`, action, ref).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

func TestSharedNumberIsFlaggedNotBlocked(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	num := uniqueWallet(t)
	a, b, c := d.casual("Alpha", ""), d.casual("Bravo", ""), d.casual("Charlie", "")

	first := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+a, wallet(num, "Alpha"))
	if first["shared_number"] != false {
		t.Fatalf("first holder flagged: %v", first)
	}
	// Same number, different person, typed differently: accepted, flagged.
	second := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+b, wallet(num[:4]+" "+num[4:7]+"-"+num[7:], "Bravo"))
	if second["shared_number"] != true || second["status"] != "pending" {
		t.Fatalf("second holder = %v", second)
	}
	if raw := d.raw(200, "lead", "GET", "/casual-payee-accounts/"+a); !strings.Contains(raw, `"shared_number":true`) || strings.Contains(raw, num) {
		t.Fatalf("history: %s", raw)
	}

	// The confirmer is told who, by name and worker number; never an id.
	rev := d.call(200, "lead", "GET", "/payee-accounts/"+second["id"].(string)+"/review", nil)
	note, _ := rev["shared_note"].(string)
	with := rev["shared_with"].([]any)
	if len(with) != 1 || !strings.Contains(note, "this number is also held by Alpha "+d.prefix+" ("+a+")") || with[0].(m)["number"] != a || with[0].(m)["kind"] != "casual" {
		t.Fatalf("review = %v", rev)
	}
	if strings.Contains(note, first["id"].(string)) {
		t.Fatal("an id on screen")
	}
	// No reason, no confirm; the message is plain and names the holder.
	got := d.call(409, "lead", "POST", "/payee-accounts/"+second["id"].(string)+"/decide", m{"approve": true})
	if e := got["error"].(string); !strings.Contains(e, a) || !strings.Contains(e, "sharedReason") {
		t.Fatalf("refusal = %q", e)
	}
	d.call(409, "lead", "POST", "/payee-accounts/"+second["id"].(string)+"/decide", m{"approve": true, "sharedReason": "   "})
	// Sending back needs only the usual note.
	// With a reason it goes through, and the reason is kept and written to the events.
	done := d.call(200, "lead", "POST", "/payee-accounts/"+second["id"].(string)+"/decide", m{"approve": true, "sharedReason": "Brothers share one phone"})
	if done["status"] != "confirmed" || done["shared_reason"] != "Brothers share one phone" {
		t.Fatalf("decided = %v", done)
	}
	if d.eventCount("confirmed_shared_number", done["ref"].(string)) != 1 ||
		d.scalar(`SELECT e.note FROM erp_staff_payee_events e WHERE e.action = 'confirmed_shared_number' AND e.account_id = $1`, second["id"]) != "Brothers share one phone" {
		t.Fatal("the reason is not in the events")
	}
	// Alpha's pending set is flagged too, now against a confirmed holder.
	revA := d.call(200, "lead", "GET", "/payee-accounts/"+first["id"].(string)+"/review", nil)
	if w := revA["shared_with"].([]any); len(w) != 1 || w[0].(m)["status"] != "confirmed" || w[0].(m)["number"] != b {
		t.Fatalf("review of first = %v", revA)
	}
	d.call(200, "lead", "POST", "/payee-accounts/"+first["id"].(string)+"/decide", m{"approve": true, "sharedReason": "Same household"})
	if feed := d.casualFeed(0, a, b); len(feed) != 2 || feed[a]["account_number"] != num {
		t.Fatalf("feed = %v", feed)
	}

	// A reason given where nothing is shared is not stored.
	own := uniqueWallet(t)
	solo := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+c, wallet(own, "Charlie"))
	ok := d.call(200, "lead", "POST", "/payee-accounts/"+solo["id"].(string)+"/decide", m{"approve": true, "sharedReason": "unneeded"})
	if ok["shared_reason"] != "" || d.eventCount("confirmed_shared_number", ok["ref"].(string)) != 0 {
		t.Fatalf("reason stored for an unshared number: %v", ok)
	}
	// The same person changing details to the same number is not "another person".
	same := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+c, m{"method": "mobile_money", "provider": "airtel", "account_name": "Charlie B", "account_number": own})
	if same["shared_number"] != false {
		t.Fatalf("own number flagged: %v", same)
	}
	d.call(200, "lead", "POST", "/payee-accounts/"+same["id"].(string)+"/decide", m{"approve": true})

	// Retired and superseded holders do not count.
	for _, id := range []string{first["id"].(string), second["id"].(string)} {
		d.call(200, "clerk", "POST", "/payee-accounts/"+id+"/retire", m{"note": "left"})
	}
	d4 := d.casual("Delta", "")
	late := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+d4, wallet(num, "Delta"))
	if late["shared_number"] != false {
		t.Fatalf("retired holders counted: %v", late)
	}
	d.call(200, "lead", "POST", "/payee-accounts/"+late["id"].(string)+"/decide", m{"approve": true})
	// Pending details sent back stop counting, too.
	e := d.casual("Echo", "")
	n2 := uniqueWallet(t)
	d.call(200, "clerk", "POST", "/casual-payee-accounts/"+d4, wallet(n2, "Delta"))
	pend := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+e, wallet(n2, "Echo"))
	if pend["shared_number"] != true {
		t.Fatalf("pending holders not counted: %v", pend)
	}
}

func TestSharedNumberFoundUnderPreviousKey(t *testing.T) {
	d := newDesks(t)
	num := uniqueWallet(t)
	a, b := d.casual("Alpha", ""), d.casual("Bravo", "")
	id := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+a, wallet(num, "Alpha"))["id"].(string)
	d.call(200, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true})

	newKey := randomPayeeKey(t)
	rotated, err := payeecrypto.New(newKey, theTestKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		back, _ := payeecrypto.New(theTestKey(t), newKey)
		d.st.SetPayeeKeys(back)
		if _, _, err := d.st.EncryptPayeeAccounts(d.ctx); err != nil {
			t.Error(err)
		}
		d.st.SetPayeeKeys(testPayeeKeys(t))
	}()
	// New key current, Alpha's row still carries the old key's fingerprint.
	d.st.SetPayeeKeys(rotated)
	bid := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+b, wallet(num, "Bravo"))["id"].(string)
	rev := d.call(200, "lead", "GET", "/payee-accounts/"+bid+"/review", nil)
	if w := rev["shared_with"].([]any); len(w) != 1 || w[0].(m)["number"] != a {
		t.Fatalf("not found under the previous key: %v", rev)
	}
	d.call(409, "lead", "POST", "/payee-accounts/"+bid+"/decide", m{"approve": true})
}

func TestSharedNumberInBatches(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	held := uniqueWallet(t)
	x := d.casual("Xray", "")
	xid := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+x, wallet(held, "Xray"))["id"].(string)
	d.call(200, "lead", "POST", "/payee-accounts/"+xid+"/decide", m{"approve": true})

	w := []string{d.casual("One", ""), d.casual("Two", ""), d.casual("Three", ""), d.casual("Four", "")}
	entry := func(no, num string) m {
		return m{"worker_no": no, "method": "mobile_money", "provider": "airtel", "account_name": "Worker " + no, "account_number": num}
	}
	twin := uniqueWallet(t)
	list := m{"site": d.prefix, "entries": []any{entry(w[0], held), entry(w[1], uniqueWallet(t)), entry(w[2], twin), entry(w[3], twin)}}
	batch := d.call(200, "clerk", "POST", "/payee-batches", list)
	bid := batch["id"].(string)
	flags := map[string]bool{}
	for _, i := range batch["items"].([]any) {
		flags[i.(m)["employee_no"].(string)] = i.(m)["shared_number"].(bool)
	}
	if !flags[w[0]] || flags[w[1]] || !flags[w[2]] || !flags[w[3]] {
		t.Fatalf("flags = %v", flags)
	}
	// The review names holders per entry; a twin inside the same list counts.
	rev := d.call(200, "lead", "GET", "/payee-batches/"+bid+"/review", nil)
	byNo := map[string]m{}
	for _, i := range rev["items"].([]any) {
		byNo[i.(m)["employee_no"].(string)] = i.(m)
	}
	if n, _ := byNo[w[0]]["shared_note"].(string); !strings.Contains(n, "Xray") || !strings.Contains(n, "("+x+")") {
		t.Fatalf("entry one: %v", byNo[w[0]])
	}
	if n, _ := byNo[w[2]]["shared_note"].(string); !strings.Contains(n, "("+w[3]+")") {
		t.Fatalf("entry three: %v", byNo[w[2]])
	}
	if len(byNo[w[1]]["shared_with"].([]any)) != 0 {
		t.Fatalf("entry two: %v", byNo[w[1]])
	}

	// Without reasons the whole list is refused, naming the entries; nothing is half confirmed.
	got := d.call(409, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true})
	if e := got["error"].(string); !strings.Contains(e, w[0]) || !strings.Contains(e, w[2]) || !strings.Contains(e, w[3]) || strings.Contains(e, w[1]+":") {
		t.Fatalf("refusal = %q", e)
	}
	if len(d.casualFeed(0, w...)) != 0 {
		t.Fatal("half confirmed")
	}
	// A reason for each, or the list's, or sending the entry back.
	ids := map[string]string{}
	for no, i := range byNo {
		ids[no] = i["id"].(string)
	}
	d.call(409, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true, "sharedReasons": []any{m{"id": ids[w[0]], "reason": "Husband's phone"}}})
	done := d.call(200, "lead", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true, "sharedReason": "Work crew leader collects pay",
		"sharedReasons": []any{m{"id": ids[w[0]], "reason": "Husband's phone"}}, "rejected": []any{m{"id": ids[w[3]], "note": "wrong number"}}})
	if done["confirmed_now"].(float64) != 3 || done["rejected_now"].(float64) != 1 {
		t.Fatalf("decided = %v", done)
	}
	reasonOf := func(no string) string {
		return d.scalar(`SELECT shared_reason FROM erp_staff_payee_accounts WHERE id = $1`, ids[no])
	}
	if reasonOf(w[0]) != "Husband's phone" || reasonOf(w[2]) != "Work crew leader collects pay" || reasonOf(w[1]) != "" || reasonOf(w[3]) != "" {
		t.Fatalf("reasons: %q %q %q %q", reasonOf(w[0]), reasonOf(w[1]), reasonOf(w[2]), reasonOf(w[3]))
	}
	if d.scalar(`SELECT COUNT(*)::text FROM erp_staff_payee_events WHERE action = 'confirmed_shared_number' AND account_id = ANY($1::uuid[])`,
		[]string{ids[w[0]], ids[w[1]], ids[w[2]], ids[w[3]]}) != "2" {
		t.Fatal("events for the shared confirmations")
	}
}

func TestSharedNumbersReport(t *testing.T) {
	d := newDesks(t)
	shared, alone := uniqueWallet(t), uniqueWallet(t)
	a, b, c := d.casual("Alpha", ""), d.casual("Bravo", ""), d.casual("Charlie", "")
	ia := d.call(200, "clerk", "POST", "/casual-payee-accounts/"+a, wallet(shared, "Alpha"))["id"].(string)
	d.call(200, "clerk", "POST", "/casual-payee-accounts/"+b, wallet(shared, "Bravo"))
	d.call(200, "clerk", "POST", "/casual-payee-accounts/"+c, wallet(alone, "Charlie"))
	d.call(200, "lead", "POST", "/payee-accounts/"+ia+"/decide", m{"approve": true, "sharedReason": "Same family"})

	d.call(403, "clerk", "GET", "/payee-accounts/shared-numbers", nil)
	d.call(403, "sup", "GET", "/payee-accounts/shared-numbers", nil)
	raw := d.raw(200, "lead", "GET", "/payee-accounts/shared-numbers")
	if strings.Contains(raw, shared) || strings.Contains(raw, alone) || strings.Contains(raw, shared[1:]) {
		t.Fatalf("the report carries a whole number: %s", raw)
	}
	if strings.Contains(raw, "account_hash") || strings.Contains(raw, ia) {
		t.Fatalf("the report carries a fingerprint or an id")
	}
	var mine m
	for _, n := range d.call(200, "lead", "GET", "/payee-accounts/shared-numbers", nil)["items"].([]any) {
		hs := n.(m)["holders"].([]any)
		for _, h := range hs {
			if h.(m)["number"] == a {
				mine = n.(m)
			}
		}
		for _, h := range hs {
			if h.(m)["number"] == c {
				t.Fatalf("a number held once is listed: %v", n)
			}
		}
	}
	if mine == nil || mine["account_number"] != "****"+shared[len(shared)-4:] || len(mine["holders"].([]any)) != 2 {
		t.Fatalf("report entry = %v", mine)
	}
	byNo := map[any]m{}
	for _, h := range mine["holders"].([]any) {
		byNo[h.(m)["number"]] = h.(m)
	}
	if h := byNo[a]; h["status"] != "confirmed" || h["confirm_reason"] != "Same family" || h["kind"] != "casual" || h["name"] != "Alpha "+d.prefix || h["confirmed_by"] == "" {
		t.Fatalf("holder a = %v", h)
	}
	if h := byNo[b]; h["status"] != "pending" || h["confirm_reason"] != "" {
		t.Fatalf("holder b = %v", h)
	}
	// Once one holder is retired the number is no longer shared.
	d.call(200, "clerk", "POST", "/payee-accounts/"+ia+"/retire", m{"note": "left"})
	for _, n := range d.call(200, "lead", "GET", "/payee-accounts/shared-numbers", nil)["items"].([]any) {
		for _, h := range n.(m)["holders"].([]any) {
			if h.(m)["number"] == a || h.(m)["number"] == b {
				t.Fatalf("a retired holder still listed: %v", n)
			}
		}
	}
}

func TestSiteSupervisorEntry(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	here := d.casual("Here", "")
	elsewhere := d.call(200, "hr", "POST", "/casuals", m{"name": "Far " + d.prefix, "job": "Picker", "site": "Gulu " + d.prefix, "started_on": day(-10), "daily_rate": 15000})["worker_no"].(string)
	nowhere := d.call(200, "hr", "POST", "/casuals", m{"name": "Nowhere " + d.prefix, "job": "Picker", "started_on": day(-10), "daily_rate": 15000})["worker_no"].(string)
	enter := func(no string) string { return "/casual-payee-accounts/" + no }
	sitesPath := "/employees/" + d.no("sup") + "/payee-sites"

	// Nobody but central HR manages sites.
	d.call(403, "sup", "PUT", sitesPath, m{"sites": []string{d.prefix}})
	d.call(403, "lead", "PUT", sitesPath, m{"sites": []string{d.prefix}})
	d.call(403, "sup", "GET", "/payee-sites", nil)
	d.call(404, "clerk", "PUT", "/employees/NOBODY-1/payee-sites", m{"sites": []string{"x"}})

	// No site assigned yet: refused everywhere.
	d.call(403, "sup", "POST", enter(here), wallet(uniqueWallet(t), "Here"))

	set := d.call(200, "clerk", "PUT", sitesPath, m{"sites": []string{"  " + strings.ToLower(d.prefix) + "  ", d.prefix, ""}})
	if sites := set["sites"].([]any); len(sites) != 1 || set["employee_no"] != d.no("sup") || sites[0].(m)["assigned_by"] != "clerk Test" {
		t.Fatalf("sites = %v", set)
	}
	if got := d.call(200, "clerk", "GET", sitesPath, nil)["items"].([]any); len(got) != 1 {
		t.Fatalf("listed = %v", got)
	}

	// Own site (any capitalisation): allowed, and the answer is masked like any other.
	ok := d.call(200, "sup", "POST", enter(here), wallet(uniqueWallet(t), "Here"))
	if ok["status"] != "pending" || ok["entered_by"] != d.no("sup") {
		t.Fatalf("entered = %v", ok)
	}
	// Another site, a worker with no site, and any employee: refused.
	d.call(403, "sup", "POST", enter(elsewhere), wallet(uniqueWallet(t), "Far"))
	d.call(409, "sup", "POST", enter(nowhere), wallet(uniqueWallet(t), "Nowhere"))
	d.call(403, "sup", "POST", "/employees/"+d.no("staff")+"/payee-accounts", bank("0123 4567 8901"))
	d.call(403, "sup", "POST", "/payee-accounts/"+ok["id"].(string)+"/retire", m{"note": "x"})
	// Never confirms, not even a list they submitted.
	d.call(403, "sup", "POST", "/payee-accounts/"+ok["id"].(string)+"/decide", m{"approve": true})
	d.call(403, "sup", "GET", "/payee-accounts/"+ok["id"].(string)+"/review", nil)
	d.call(403, "sup", "POST", "/payee-batches/import-casual-mobile-money", m{"site": d.prefix})

	// Batches: own site only, and every worker in it at that site.
	w2, w3 := d.casual("Two", ""), d.casual("Three", "")
	entry := func(no string) m {
		return m{"worker_no": no, "method": "mobile_money", "provider": "airtel", "account_name": "W " + no, "account_number": uniqueWallet(t)}
	}
	d.call(403, "sup", "POST", "/payee-batches", m{"site": "Gulu " + d.prefix, "entries": []any{entry(elsewhere)}})
	d.call(409, "sup", "POST", "/payee-batches", m{"site": d.prefix, "entries": []any{entry(w2), entry(elsewhere)}})
	batch := d.call(200, "sup", "POST", "/payee-batches", m{"site": d.prefix, "entries": []any{entry(w2), entry(w3)}})
	bid := batch["id"].(string)
	if batch["submitted_by"] != d.no("sup") || batch["entries"].(float64) != 2 {
		t.Fatalf("batch = %v", batch)
	}
	d.call(403, "sup", "POST", "/payee-batches/"+bid+"/decide", m{"approve": true})
	// They may take back their own list; a list for a site they lost is out of reach.
	d.call(200, "sup", "POST", "/payee-batches/"+bid+"/withdraw", nil)
	// Withdrawing single entries: at own site yes, another site no (even if entered by central HR).
	far := d.call(200, "clerk", "POST", enter(elsewhere), wallet(uniqueWallet(t), "Far"))
	d.call(403, "sup", "POST", "/payee-accounts/"+far["id"].(string)+"/withdraw", nil)
	d.call(200, "sup", "POST", "/payee-accounts/"+ok["id"].(string)+"/withdraw", nil)
	staffEntry := d.call(200, "clerk", "POST", "/employees/"+d.no("staff")+"/payee-accounts", bank("0123 4567 8901"))
	d.call(403, "sup", "POST", "/payee-accounts/"+staffEntry["id"].(string)+"/withdraw", nil)

	// Central HR is unscoped: any site, with no assignment at all.
	d.call(200, "clerk", "POST", enter(nowhere), wallet(uniqueWallet(t), "Nowhere"))
	d.call(200, "clerk", "POST", "/payee-accounts/"+far["id"].(string)+"/withdraw", nil)
	d.call(200, "clerk", "POST", "/payee-batches", m{"site": "Gulu " + d.prefix, "entries": []any{entry(elsewhere)}})

	// Changing sites takes effect at once, and is kept.
	d.call(200, "clerk", "PUT", sitesPath, m{"sites": []string{"Gulu " + d.prefix}})
	d.call(403, "sup", "POST", enter(w2), wallet(uniqueWallet(t), "Two"))
	gulu := d.call(200, "hr", "POST", "/casuals", m{"name": "Gulu Two " + d.prefix, "job": "Picker", "site": "Gulu " + d.prefix, "started_on": day(-10), "daily_rate": 15000})["worker_no"].(string)
	d.call(200, "sup", "POST", enter(gulu), wallet(uniqueWallet(t), "Gulu Two"))
	if d.scalar(`SELECT string_agg(action || ':' || site, ',' ORDER BY created_at, site) FROM erp_staff_payee_site_events WHERE employee_no = $1`, d.no("sup")) !=
		"added:"+d.prefix+",removed:"+d.prefix+",added:Gulu "+d.prefix && d.scalar(`SELECT COUNT(*)::text FROM erp_staff_payee_site_events WHERE employee_no = $1`, d.no("sup")) != "3" {
		t.Fatal("site changes are not kept")
	}
	d.call(200, "clerk", "PUT", sitesPath, m{"sites": []string{}})
	d.call(403, "sup", "POST", enter(gulu), wallet(uniqueWallet(t), "Gulu Two"))
}
