package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"iag-erp/backend/internal/warehouse"
)

type noAuth struct{}

func (noAuth) AuthorizeRequest(_ context.Context, r *http.Request) error {
	r.Header.Set("Authorization", "Bearer test")
	return nil
}

// fakeStore stands in for iag-warehouse: one laptop, gloves in stock, and it
// remembers who holds the laptop.
type fakeStore struct {
	mu        sync.Mutex
	holder    string
	dept      string
	checkIns  int
	lastIssue map[string]any
	// answered replays the first answer to a repeated Idempotency-Key, as the
	// real store does (Go's client resends such a POST on a dropped connection).
	answered map[string][]byte
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Header.Get("Idempotency-Key")
	if prev, ok := f.answered[key]; ok && key != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(prev[0])<<8 | int(prev[1]))
		_, _ = w.Write(prev[2:])
		return
	}
	reply := func(code int, v any) {
		raw, _ := json.Marshal(v)
		if key != "" {
			if f.answered == nil {
				f.answered = map[string][]byte{}
			}
			f.answered[key] = append([]byte{byte(code >> 8), byte(code)}, raw...)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write(raw)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/staff-issue/catalogue":
		f.dept = r.URL.Query().Get("department")
		assets := []any{}
		if f.holder == "" {
			assets = append(assets, map[string]any{"tag": "LT-1", "sku": "LAP", "name": "Laptop", "material_class": "equipment", "bin": "B1", "condition": "good"})
		}
		reply(200, map[string]any{"assets": assets, "stock": []any{map[string]any{"sku": "GLV", "name": "Gloves", "uom": "pair", "available": 10}}})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/staff-issue":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.lastIssue = body
		assets := []any{}
		tags, _ := body["assets"].([]any)
		for _, t := range tags {
			if f.holder != "" {
				reply(409, map[string]any{"error": t.(string) + " is already out with " + f.holder})
				return
			}
			f.holder = body["name"].(string)
			assets = append(assets, map[string]any{"tag": t, "sku": "LAP", "name": "Laptop", "material_class": "equipment", "bin": "B1", "condition": "good"})
		}
		stock := []any{}
		issueNo := ""
		lines, _ := body["stock"].([]any)
		for _, l := range lines {
			line := l.(map[string]any)
			stock = append(stock, map[string]any{"sku": line["sku"], "name": "Gloves", "uom": "pair", "qty": line["qty"]})
			issueNo = "ISS-0007"
		}
		reply(201, map[string]any{"assets": assets, "issue_no": issueNo, "stock": stock})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/assets/LT-1/check-in":
		f.checkIns++
		f.holder = ""
		reply(200, map[string]any{"asset_tag": "LT-1"})
	default:
		reply(404, map[string]any{"error": "not found"})
	}
}

// Issuing from inventory: HR picks a person and items from the store, the
// store hands them over, HR records who holds what; returns go back to the
// store, and a lost one stays out for the store to write off.
func TestIssueFromInventory(t *testing.T) {
	d := newDesks(t)
	staff := d.no("staff")

	// Not connected: said in words.
	if got := d.call(503, "hr", "GET", "/staff-items/inventory", nil); got["code"] != "inventory_not_connected" {
		t.Fatalf("not connected: %v", got)
	}
	f := &fakeStore{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	d.api.Warehouse = warehouse.New(srv.URL, noAuth{})

	// No department: the store would not know whose stock it is.
	d.call(409, "hr", "POST", "/staff-items/issue-from-inventory", m{"employee_no": staff, "assets": []string{"LT-1"}})
	d.sql(`INSERT INTO erp_departments (code, name) VALUES ($1, 'Stores test') ON CONFLICT DO NOTHING`, d.prefix)
	d.sql(`UPDATE erp_employees SET department_id = (SELECT id FROM erp_departments WHERE code = $1) WHERE employee_no = $2`, d.prefix, staff)
	t.Cleanup(func() {
		d.sql(`DELETE FROM erp_staff_stock_issues WHERE employee_id IN (SELECT id FROM erp_employees WHERE employee_no LIKE $1)`, d.prefix+"%")
		d.sql(`DELETE FROM erp_staff_item_issues WHERE item_id IN (SELECT id FROM erp_staff_items WHERE tag = 'LT-1')`)
		d.sql(`DELETE FROM erp_staff_items WHERE tag = 'LT-1'`)
	})

	cat := d.call(200, "hr", "GET", "/staff-items/inventory?employee_no="+staff, nil)
	if f.dept != d.prefix || len(cat["assets"].([]any)) != 1 || len(cat["stock"].([]any)) != 1 {
		t.Fatalf("catalogue for %q: %v", f.dept, cat)
	}
	d.call(409, "hr", "POST", "/staff-items/issue-from-inventory", m{"employee_no": staff})

	got := d.call(200, "hr", "POST", "/staff-items/issue-from-inventory", m{"employee_no": staff, "assets": []string{"LT-1"},
		"stock": []m{{"sku": "GLV", "qty": 2}}})
	if got["issue_no"] != "ISS-0007" || f.lastIssue["employee_no"] != staff || f.lastIssue["department"] != d.prefix {
		t.Fatalf("issue answered %v; store got %v", got, f.lastIssue)
	}
	item := find(d, d.call(200, "hr", "GET", "/staff-items", nil), "tag", "LT-1")
	if item["employee_no"] != staff || item["source"] != "inventory" {
		t.Fatalf("register row %v", item)
	}
	gear := find(d, d.call(200, "hr", "GET", "/staff-gear", nil), "employee_no", staff)
	if gear["item"] != "Gloves" || gear["issue_no"] != "ISS-0007" {
		t.Fatalf("gear row %v", gear)
	}
	desk := d.call(200, "staff", "GET", "/me/desk", nil)
	if len(desk["gear"].([]any)) != 1 || len(desk["items"].([]any)) != 1 {
		t.Fatalf("My HR shows items %v gear %v", desk["items"], desk["gear"])
	}

	// Inventory's own items are changed in Inventory, and issued with Issue items.
	p := "/staff-items/" + item["id"].(string)
	d.call(409, "hr", "PATCH", p, m{"tag": "LT-1", "name": "Laptop", "kind": "device", "condition": "good"})
	d.call(409, "hr", "POST", p+"/issue", m{"employee_no": d.no("other")})

	// Somebody holds it: the store's words come through.
	other := d.no("other")
	d.sql(`UPDATE erp_employees SET department_id = (SELECT id FROM erp_departments WHERE code = $1) WHERE employee_no = $2`, d.prefix, other)
	refused := d.call(409, "hr", "POST", "/staff-items/issue-from-inventory", m{"employee_no": other, "assets": []string{"LT-1"}})
	if !strings.Contains(refused["error"].(string), "already out with") {
		t.Fatalf("held laptop: %v", refused)
	}

	// Returned: back to the store, off the person.
	d.call(200, "hr", "POST", p+"/return", m{"condition": "good"})
	if f.checkIns != 1 {
		t.Fatalf("the store was told %d times", f.checkIns)
	}
	if item := find(d, d.call(200, "hr", "GET", "/staff-items", nil), "tag", "LT-1"); item["employee_no"] != "" {
		t.Fatalf("still held after return: %v", item)
	}

	// Lost: HR records it; the store is not told it came back.
	d.call(200, "hr", "POST", "/staff-items/issue-from-inventory", m{"employee_no": other, "assets": []string{"LT-1"}})
	d.call(200, "hr", "POST", p+"/return", m{"condition": "lost"})
	if f.checkIns != 1 {
		t.Fatal("a lost laptop was checked back in")
	}
}
