package handlers

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"sync"
	"testing"

	"iag-erp/backend/internal/payeecrypto"
)

var (
	keyOnce  sync.Once
	testKeyB string
)

func randomPayeeKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// theTestKey is one random key for the whole test run: rows sealed by one test
// stay readable by the next. Nothing is read from the environment or written down.
func theTestKey(t *testing.T) string {
	keyOnce.Do(func() { testKeyB = randomPayeeKey(t) })
	return testKeyB
}

func testPayeeKeys(t *testing.T) *payeecrypto.Keyring {
	k, err := payeecrypto.New(theTestKey(t), "")
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (d *desks) scalar(q string, args ...any) string {
	d.t.Helper()
	var out *string
	if err := d.pool.QueryRow(d.ctx, q, args...).Scan(&out); err != nil {
		d.t.Fatal(err)
	}
	if out == nil {
		return "<null>"
	}
	return *out
}

func TestPayeeNumbersAreSealedAtRest(t *testing.T) {
	d := newDesks(t)
	path := "/employees/" + d.no("staff") + "/payee-accounts"
	entered := d.call(200, "clerk", "POST", path, bank("0123 4567 8901"))
	id := entered["id"].(string)

	// Nothing in the row, or its history, holds the number in any form.
	row := d.scalar(`SELECT a::text FROM erp_staff_payee_accounts a WHERE id = $1`, id)
	for _, plain := range []string{"012345678901", "0123 4567 8901", "0123-4567-8901"} {
		if strings.Contains(row, plain) {
			t.Fatalf("the row holds the number: %s", row)
		}
	}
	if enc := d.scalar(`SELECT account_enc FROM erp_staff_payee_accounts WHERE id = $1`, id); !strings.HasPrefix(enc, testPayeeKeys(t).CurrentID()+":") {
		t.Fatalf("account_enc = %q", enc)
	}
	if got := d.scalar(`SELECT account_number FROM erp_staff_payee_accounts WHERE id = $1`, id); got != "<null>" {
		t.Fatalf("plaintext column = %q", got)
	}
	if got := d.scalar(`SELECT account_last4 FROM erp_staff_payee_accounts WHERE id = $1`, id); got != "8901" {
		t.Fatalf("last4 = %q", got)
	}
	if got := d.scalar(`SELECT length(account_hash)::text FROM erp_staff_payee_accounts WHERE id = $1`, id); got != "64" {
		t.Fatalf("hash length = %q", got)
	}
	if got := d.scalar(`SELECT COUNT(*)::text FROM erp_staff_payee_events e WHERE e::text LIKE '%012345678901%'`); got != "0" {
		t.Fatalf("history holds the number: %s", got)
	}
	// Masked answers still show the last four; the review opens the whole number.
	if entered["account_number"] != "****8901" {
		t.Fatalf("entered = %v", entered)
	}
	d.sql(`UPDATE erp_employees SET user_id = $2 WHERE employee_no = $1`, d.no("lead"), d.sub("lead"))
	if review := d.call(200, "lead", "GET", "/payee-accounts/"+id+"/review", nil); review["account_number_full"] != "012345678901" {
		t.Fatalf("review = %v", review)
	}

	// "The same details" is judged on the fingerprint: spacing does not hide it.
	d.call(200, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true})
	d.call(409, "clerk", "POST", path, bank("0123-4567-8901"))
	d.call(200, "clerk", "POST", path, bank("0123 4567 8902"))

	// Finance still gets the whole number.
	d.st.SetStaffPayeeSync(true)
	if got := d.feed(0); len(got) != 1 || got[0].(m)["account_number"] != "012345678901" {
		t.Fatalf("feed = %v", got)
	}
}

func TestPayeeDetailsRefusedWithoutTheKey(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	staff := "/employees/" + d.no("staff") + "/payee-accounts"
	waiting := d.call(200, "clerk", "POST", staff, bank("0123 4567 8901"))["id"].(string)
	worker := d.casual("Keyless", "")
	d.sql(`UPDATE erp_employees SET user_id = $2 WHERE employee_no = $1`, d.no("lead"), d.sub("lead"))

	d.st.SetPayeeKeys(nil)
	defer d.st.SetPayeeKeys(testPayeeKeys(t))
	want := "payee details can't be stored until the encryption key is set"
	for name, c := range map[string][3]string{
		"enter staff":  {"clerk", "POST", staff},
		"enter casual": {"clerk", "POST", "/casual-payee-accounts/" + worker},
		"batch":        {"clerk", "POST", "/payee-batches"},
		"import":       {"clerk", "POST", "/payee-batches/import-casual-mobile-money"},
	} {
		got := d.call(503, c[0], c[1], c[2], m{"site": d.prefix, "method": "bank", "bank_name": "Stanbic", "account_name": "A", "account_number": "12345678",
			"entries": []any{m{"worker_no": worker, "method": "bank", "bank_name": "Stanbic", "account_name": "A", "account_number": "12345678"}}})
		if got["error"] != want {
			t.Fatalf("%s: %v", name, got)
		}
	}
	// Confirming and reading are refused too, and nothing was stored in the clear.
	d.call(503, "lead", "POST", "/payee-accounts/"+waiting+"/decide", m{"approve": true})
	if got := d.call(503, "lead", "GET", "/payee-accounts/"+waiting+"/review", nil); got["error"] == nil {
		t.Fatalf("review: %v", got)
	}
	d.asService(503, "iag-finance", "GET", "/finance/staff-payees", nil)
	if got := d.scalar(`SELECT COUNT(*)::text FROM erp_staff_payee_accounts WHERE account_number IS NOT NULL`); got != "0" {
		t.Fatalf("%s rows hold plaintext", got)
	}
	// Everything that needs no number still works, and a refusal needs no key.
	d.call(200, "lead", "GET", "/payee-accounts?status=pending", nil)
	d.call(200, "lead", "POST", "/payee-accounts/"+waiting+"/decide", m{"approve": false, "note": "Check again"})
	d.call(200, "clerk", "GET", staff, nil)
}

func TestPlaintextRowsAreSealedAtBoot(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	// A row as the first form of migration 037 would have left it.
	d.sql(`INSERT INTO erp_staff_payee_accounts (ref, employee_id, method, bank_name, account_name, account_number, entered_by_employee_no, status, confirmed_at, seq)
		VALUES ($2, (SELECT id FROM erp_employees WHERE employee_no = $1), 'bank', 'Stanbic', 'Old Row', '55550000111122', 'SOMEONE', 'confirmed', NOW(), nextval('erp_staff_payee_feed_seq'))`,
		d.no("staff"), "PAYEE-L"+d.prefix)
	// Until it is sealed it still reads (Finance is not cut off) but is shown masked.
	if got := d.feed(0); len(got) != 1 || got[0].(m)["account_number"] != "55550000111122" {
		t.Fatalf("legacy feed = %v", got)
	}
	list := d.raw(200, "lead", "GET", "/employees/"+d.no("staff")+"/payee-accounts")
	if strings.Contains(list, "55550000111122") || !strings.Contains(list, "****1122") {
		t.Fatalf("legacy list = %s", list)
	}
	if n, err := d.st.PayeeClearRows(d.ctx); err != nil || n != 1 {
		t.Fatalf("clear rows = %d, %v", n, err)
	}
	sealed, resealed, err := d.st.EncryptPayeeAccounts(d.ctx)
	if err != nil || sealed != 1 || resealed != 0 {
		t.Fatalf("sealed %d, resealed %d, %v", sealed, resealed, err)
	}
	if row := d.scalar(`SELECT a::text FROM erp_staff_payee_accounts a WHERE ref = $1`, "PAYEE-L"+d.prefix); strings.Contains(row, "55550000111122") {
		t.Fatalf("still in the clear: %s", row)
	}
	if got := d.feed(0); len(got) != 1 || got[0].(m)["account_number"] != "55550000111122" {
		t.Fatalf("sealed feed = %v", got)
	}
	if n, _ := d.st.PayeeClearRows(d.ctx); n != 0 {
		t.Fatalf("%d clear rows left", n)
	}
	// Running it again finds nothing to do.
	if s, r, err := d.st.EncryptPayeeAccounts(d.ctx); err != nil || s+r != 0 {
		t.Fatalf("second run: %d %d %v", s, r, err)
	}
	// A row's sealed number does not open on another row.
	other := d.call(200, "clerk", "POST", "/employees/"+d.no("manager")+"/payee-accounts", bank("9999 8888 7777"))["id"].(string)
	own := d.scalar(`SELECT account_enc FROM erp_staff_payee_accounts WHERE id = $1`, other)
	d.sql(`UPDATE erp_staff_payee_accounts SET account_enc = (SELECT account_enc FROM erp_staff_payee_accounts WHERE ref = $2) WHERE id = $1`, other, "PAYEE-L"+d.prefix)
	d.sql(`UPDATE erp_employees SET user_id = $2 WHERE employee_no = $1`, d.no("lead"), d.sub("lead"))
	d.call(500, "lead", "GET", "/payee-accounts/"+other+"/review", nil)
	// Put it back, so a later boot-time run does not stumble on it.
	d.sql(`UPDATE erp_staff_payee_accounts SET account_enc = $2 WHERE id = $1`, other, own)
}

func TestPayeeKeyRotation(t *testing.T) {
	d := newDesks(t)
	d.st.SetStaffPayeeSync(true)
	path := "/employees/" + d.no("staff") + "/payee-accounts"
	id := d.call(200, "clerk", "POST", path, bank("0123 4567 8901"))["id"].(string)
	d.call(200, "lead", "POST", "/payee-accounts/"+id+"/decide", m{"approve": true})
	oldSealed := d.scalar(`SELECT account_enc FROM erp_staff_payee_accounts WHERE id = $1`, id)

	newKey := randomPayeeKey(t)
	rotated, err := payeecrypto.New(newKey, theTestKey(t))
	if err != nil {
		t.Fatal(err)
	}
	// Whatever happens, put every row back under the run's own key for the next test.
	defer func() {
		back, _ := payeecrypto.New(theTestKey(t), newKey)
		d.st.SetPayeeKeys(back)
		if _, _, err := d.st.EncryptPayeeAccounts(d.ctx); err != nil {
			t.Error(err)
		}
		d.st.SetPayeeKeys(testPayeeKeys(t))
	}()

	// New key current, old one previous: old rows still open, before anything is re-sealed.
	d.st.SetPayeeKeys(rotated)
	if got := d.feed(0); len(got) != 1 || got[0].(m)["account_number"] != "012345678901" {
		t.Fatalf("feed under the rotated ring = %v", got)
	}
	// Identical details are still recognised while the fingerprints are old.
	d.call(409, "clerk", "POST", path, bank("0123 4567 8901"))
	// Boot re-seals under the new key.
	sealed, resealed, err := d.st.EncryptPayeeAccounts(d.ctx)
	if err != nil || sealed != 0 || resealed < 1 {
		t.Fatalf("sealed %d, resealed %d, %v", sealed, resealed, err)
	}
	if now := d.scalar(`SELECT account_enc FROM erp_staff_payee_accounts WHERE id = $1`, id); now == oldSealed || !rotated.IsCurrent(now) {
		t.Fatalf("not re-sealed: %q", now)
	}
	d.call(409, "clerk", "POST", path, bank("0123 4567 8901"))
	// With the old key dropped, the new one alone opens everything.
	only, _ := payeecrypto.New(newKey, "")
	d.st.SetPayeeKeys(only)
	if got := d.feed(0); len(got) != 1 || got[0].(m)["account_number"] != "012345678901" {
		t.Fatalf("feed under the new key alone = %v", got)
	}
}
