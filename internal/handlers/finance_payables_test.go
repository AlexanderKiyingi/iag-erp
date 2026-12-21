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

// asService calls as another service, signed in with its own client id.
func (d *desks) asService(want int, client, method, path string, body any) map[string]any {
	d.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "test", "aud": []string{"iag.erp"}, "sub": client,
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "principal_type": "service", "client_id": client,
		"permissions": []string{"service.invoke"}})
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
		d.t.Fatalf("%s %s %s: got %d, want %d: %s", client, method, path, w.Code, want, w.Body)
	}
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

// payables is what HR has handed Finance, by key.
func (d *desks) payables() map[string]m {
	d.t.Helper()
	out := map[string]m{}
	for _, i := range d.asService(200, "iag-finance", "GET", "/finance/staff-payables?after=0&limit=500", nil)["items"].([]any) {
		out[i.(m)["key"].(string)] = i.(m)
	}
	return out
}

// approve takes a request through every desk it waits at.
func (d *desks) approve(id string) map[string]any {
	d.t.Helper()
	path := "/staff-requests/" + id
	for range 5 {
		got := d.call(200, "hr", "GET", path, nil)
		who := map[any]string{"manager": "manager", "hr": "hr", "finance": "finance", "director": "director"}[got["stage"]]
		if who == "" {
			return got
		}
		d.call(200, who, "POST", path+"/decide", m{"approve": true})
	}
	d.t.Fatal("still waiting after five desks")
	return nil
}

func (d *desks) expense(amount int) map[string]any {
	return d.call(200, "staff", "POST", "/staff-requests", m{"kind": "expense", "title": "Fuel " + uuid.NewString()[:6], "note": "Generator",
		"amount": amount, "receipt": m{"name": "r.txt", "data_url": receipt}})
}

func TestStaffPaymentsInFinance(t *testing.T) {
	d := newDesks(t)
	d.setRates()
	for who := range deskRoles {
		d.sql(`UPDATE erp_employees SET user_id = $2 WHERE employee_no = $1`, d.no(who), d.sub(who))
	}
	userID := func(who string) string { return d.sub(who).String() }

	// Before the switch, HR's Pay desk pays, and that voucher is on the list
	// Finance gets of what never reached its books.
	early := d.approve(d.expense(4000)["id"].(string))
	voucher := d.call(200, "payer", "POST", "/payment-vouchers", m{"ids": []any{early["id"]}, "method": "petty_cash"})
	waiting := d.approve(d.expense(3000)["id"].(string))
	if waiting["stage"] != "to_pay" {
		t.Fatalf("waiting = %v", waiting["stage"])
	}
	if _, ok := d.payables()[waiting["request_no"].(string)]; ok {
		t.Fatal("handed to Finance with the switch off")
	}

	d.st.SetStaffPaymentsInFinance(true)
	if got := d.call(200, "staff", "GET", "/staff-payments/mode", nil); got["paid_in_finance"] != true {
		t.Fatalf("mode = %v", got)
	}
	// What was waiting is handed over when the switch goes on, once.
	if n, err := d.st.HandOverWaiting(d.ctx); err != nil || n < 1 {
		t.Fatalf("handed over %d (%v)", n, err)
	}
	if n, _ := d.st.HandOverWaiting(d.ctx); n != 0 {
		t.Fatalf("handed over %d more on a second run", n)
	}
	if p := d.payables()[waiting["request_no"].(string)]; p == nil || p["payable"] != 3000.0 {
		t.Fatalf("waiting expense = %v", p)
	}

	// Only Finance's own sign-in reads the hand-over: no person, no other service.
	d.call(403, "finance", "GET", "/finance/staff-payables", nil)
	d.asService(403, "iag-procurement", "GET", "/finance/staff-payables", nil)
	d.asService(403, "iag-procurement", "POST", "/finance/staff-payables/paid", m{})

	// An expense, approved: Finance owes it, and HR's Pay desk no longer pays.
	exp := d.approve(d.expense(5000)["id"].(string))
	if exp["stage"] != "to_pay" || exp["waiting_on"] != "Finance" {
		t.Fatalf("expense = %v, waiting on %v", exp["stage"], exp["waiting_on"])
	}
	p := d.payables()[exp["request_no"].(string)]
	if p == nil || p["kind"] != "expense" || p["expense"] != 5000.0 || p["payable"] != 5000.0 || p["employee_no"] != d.no("staff") {
		t.Fatalf("expense payable = %v", p)
	}
	approvers := p["approver_user_ids"].([]any)
	if len(approvers) != 2 || p["payee_user_id"] != userID("staff") {
		t.Fatalf("approvers %v, payee %v", approvers, p["payee_user_id"])
	}
	for _, who := range []string{"manager", "finance"} {
		if !strings.Contains(strings.Join(func() []string {
			var s []string
			for _, a := range approvers {
				s = append(s, a.(string))
			}
			return s
		}(), ","), userID(who)) {
			t.Errorf("%s is not among the approvers %v", who, approvers)
		}
	}
	got := d.call(409, "payer", "POST", "/payment-vouchers", m{"ids": []any{exp["id"]}, "method": "mobile_money"})
	if !strings.Contains(got["error"].(string), "Finance pays this now") {
		t.Errorf("pay desk said %v", got)
	}

	// A trip: the per diem is expense, the travel money an advance.
	trip := d.call(200, "staff", "POST", "/staff-requests", m{"kind": "trip", "title": "Gulu", "note": "Farmers", "starts_on": day(-4),
		"ends_on": day(-2), "trip": m{"zone": "Other districts", "transport": "Bus", "fares": 60000}})
	trip = d.approve(trip["id"].(string))
	tp := d.payables()[trip["request_no"].(string)]
	if tp == nil || tp["expense"] != 250000.0 || tp["advance"] != 60000.0 || tp["payable"] != 310000.0 {
		t.Fatalf("trip payable = %v", tp)
	}

	// Finance pays both; HR marks them paid with Finance's number.
	paid := m{"payment_no": "SP-2026-0001", "paid_on": day(0), "method": "bank_transfer",
		"keys": []any{exp["request_no"], trip["request_no"]}}
	if got := d.asService(200, "iag-finance", "POST", "/finance/staff-payables/paid", paid); got["marked"] != 2.0 {
		t.Fatalf("marked %v", got)
	}
	if got := d.asService(200, "iag-finance", "POST", "/finance/staff-payables/paid", paid); got["marked"] != 0.0 {
		t.Fatalf("saying it again marked %v", got)
	}
	d.asService(409, "iag-finance", "POST", "/finance/staff-payables/paid", m{"payment_no": "SP-2026-0002", "paid_on": day(0),
		"keys": []any{exp["request_no"]}})
	d.asService(409, "iag-finance", "POST", "/finance/staff-payables/paid", m{"payment_no": "SP-2026-0003", "paid_on": day(0),
		"keys": []any{"NOPE-1"}})
	if got := d.call(200, "staff", "GET", "/staff-requests/"+exp["id"].(string), nil); got["stage"] != "paid" || got["voucher_no"] != "SP-2026-0001" {
		t.Fatalf("after Finance paid: %v %v", got["stage"], got["voucher_no"])
	}

	// The trip's accounts turn what was spent into expense, with nothing to pay.
	d.call(200, "staff", "POST", "/staff-requests/"+trip["id"].(string)+"/accounts", m{"spent": 50000, "returned": true,
		"report": "Met 12 farmers", "receipt": m{"name": "bus.txt", "data_url": receipt}})
	d.call(200, "finance", "POST", "/staff-requests/"+trip["id"].(string)+"/decide", m{"approve": true})
	acc := d.payables()[trip["request_no"].(string)+":accounts"]
	if acc == nil || acc["expense"] != 50000.0 || acc["clear_advance"] != 50000.0 || acc["payable"] != 0.0 ||
		!strings.Contains(acc["note"].(string), "handed back in cash: 10000") {
		t.Fatalf("trip accounts = %v", acc)
	}

	// A loan, granted, is lent: Finance pays it out and is owed it back.
	loan := d.call(200, "staff", "POST", "/staff-requests", m{"kind": "loan", "note": "Roof", "amount": 600000, "months": 6})
	loan = d.approve(loan["id"].(string))
	lp := d.payables()[loan["request_no"].(string)]
	if loan["stage"] != "approved" || lp == nil || lp["kind"] != "loan" || lp["advance"] != 600000.0 || lp["payable"] != 600000.0 {
		t.Fatalf("loan %v, payable %v", loan["stage"], lp)
	}
	d.asService(200, "iag-finance", "POST", "/finance/staff-payables/paid", m{"payment_no": "SP-2026-0004", "paid_on": day(0),
		"keys": []any{loan["request_no"]}})
	if got := d.call(200, "staff", "GET", "/staff-requests/"+loan["id"].(string), nil); got["stage"] != "approved" || got["voucher_no"] != "SP-2026-0004" {
		t.Fatalf("paid loan: %v %v", got["stage"], got["voucher_no"])
	}

	// Casual wages go over when the day is approved; HR no longer pays or reopens it.
	w := d.call(200, "hr", "POST", "/casuals", m{"name": "Casual " + d.prefix, "job": "Loader", "site": "Kampala", "started_on": day(-30),
		"daily_rate": 20000, "phone": d.prefix})
	d.call(200, "hr", "POST", "/casual-sheet", m{"date": day(-1), "rows": []any{m{"casual_id": w["id"], "worked": true}}})
	deskRoles["other"] = deskRoles["hr"]
	defer func() { deskRoles["other"] = nil }()
	d.call(200, "other", "POST", "/casual-sheet/approve", m{"date": day(-1)})
	cw := d.payables()["CW:"+w["worker_no"].(string)+":"+day(-1)]
	if cw == nil || cw["kind"] != "casual_wages" || cw["payable"] != 20000.0 || len(cw["approver_user_ids"].([]any)) != 2 {
		t.Fatalf("casual wages = %v", cw)
	}
	d.call(409, "finance", "POST", "/casual-wages/pay", m{"up_to": day(0), "method": "petty_cash"})
	d.call(409, "hr", "POST", "/casuals/"+w["id"].(string)+"/reopen", m{"date": day(-1)})

	// Reading after the last number Finance saw gives nothing new.
	var last float64
	for _, p := range d.payables() {
		last = max(last, p["seq"].(float64))
	}
	if items := d.asService(200, "iag-finance", "GET", "/finance/staff-payables?after="+jsonNum(last), nil)["items"].([]any); len(items) != 0 {
		t.Errorf("%d items after the last number", len(items))
	}

	// What HR's Pay desk paid before the switch, for Finance's books.
	past := d.asService(200, "iag-finance", "GET", "/finance/hr-vouchers?since="+day(-1), nil)
	find(d, past, "voucher_no", voucher["voucher_no"])
}

func jsonNum(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}
