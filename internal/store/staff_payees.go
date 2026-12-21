package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"iag-erp/backend/internal/payeecrypto"
)

// Where staff money is paid to (decision 2026-12-22; migration 037).
//
// Finance pays all staff money but holds no staff bank or mobile-money
// details: HR has them. HR keeps one set per person, entered by one person and
// confirmed by another, and Finance reads the confirmed sets with its own
// service sign-in. Browsers never get a whole account number except the
// confirmer, once, on the review screen; every other answer shows the last four.

// PayeeKeyMissing is why details cannot be stored or read: the encryption key
// is not set (or is not a usable key). Nothing is ever stored in the clear
// instead. The HTTP answer is a plain 503.
type PayeeKeyMissing struct{ Reading bool }

func (e PayeeKeyMissing) Error() string {
	if e.Reading {
		return "payee details can't be read until the encryption key is set"
	}
	return "payee details can't be stored until the encryption key is set"
}

// SetPayeeKeys gives the service the key account numbers are sealed with.
// Without one, entering and confirming details are refused.
func (s *Store) SetPayeeKeys(k *payeecrypto.Keyring) { s.payeeKeys = k }

func (s *Store) payeeKeyring(reading bool) (*payeecrypto.Keyring, error) {
	if s.payeeKeys == nil {
		return nil, PayeeKeyMissing{Reading: reading}
	}
	return s.payeeKeys, nil
}

// SetStaffPayeeSync switches the feed Finance reads on. Called once at boot.
func (s *Store) SetStaffPayeeSync(on bool) { s.staffPayeeSync = on }

// StaffPayeeSync reports whether the feed is on.
func (s *Store) StaffPayeeSync() bool { return s.staffPayeeSync }

// PayeeAccountInput is what is typed: bank details or a wallet.
type PayeeAccountInput struct {
	Method        string `json:"method"` // bank | mobile_money
	BankName      string `json:"bank_name"`
	Branch        string `json:"branch"`
	AccountName   string `json:"account_name"`
	AccountNumber string `json:"account_number"` // the wallet's phone number for mobile money
	SwiftBIC      string `json:"swift_bic"`
	Provider      string `json:"provider"` // mtn | airtel, for mobile money
	Currency      string `json:"currency"`
}

// PayeeAccount is a set of details as every HR answer shows it: the number is
// masked to its last four.
type PayeeAccount struct {
	ID  uuid.UUID `json:"id"`
	Ref string    `json:"ref"`
	// EmployeeNo is the person's number: an employee's, or for a casual worker
	// (PayeeKind "casual") their worker_no.
	EmployeeNo    string     `json:"employee_no"`
	EmployeeName  string     `json:"employee_name"`
	PayeeKind     string     `json:"payee_kind"` // employee | casual
	BatchRef      string     `json:"batch_ref"`  // PYB-2026-0001 when entered in a batch
	Method        string     `json:"method"`
	BankName      string     `json:"bank_name"`
	Branch        string     `json:"branch"`
	AccountName   string     `json:"account_name"`
	AccountNumber string     `json:"account_number"` // masked: ****1234
	AccountLast4  string     `json:"account_last4"`
	SwiftBIC      string     `json:"swift_bic"`
	Provider      string     `json:"provider"`
	Currency      string     `json:"currency"`
	Status        string     `json:"status"`
	EnteredBy     string     `json:"entered_by"`
	EnteredByName string     `json:"entered_by_name"`
	EnteredAt     time.Time  `json:"entered_at"`
	DecidedBy     string     `json:"decided_by"`
	DecidedByName string     `json:"decided_by_name"`
	DecidedAt     *time.Time `json:"decided_at,omitempty"`
	DecisionNote  string     `json:"decision_note"`
	ConfirmedAt   *time.Time `json:"confirmed_at,omitempty"`
	// SharedNumber: another person's pending or confirmed details carry the
	// same number. Allowed, but the confirmer is told and must give a reason.
	SharedNumber bool `json:"shared_number"`
	// SharedReason is why the confirmer said sharing was right.
	SharedReason string `json:"shared_reason"`
	// enc is the sealed number, legacy a plaintext one from before sealing
	// (emptied at boot once the key is set). Neither is ever sent.
	enc, legacy string
	// linkedEmployeeNo is the staff number of a casual worker who has been
	// moved to a contract: they may not confirm their own details either.
	linkedEmployeeNo string
}

// PayeeAccountFull is the same with the whole number: for the confirmer's
// review screen and for Finance's feed, nowhere else.
type PayeeAccountFull struct {
	PayeeAccount
	FullAccountNumber string `json:"account_number_full"`
	// SharedWith is who else holds this number (names and staff or worker
	// numbers), filled for the confirmer's review; SharedNote says it in words.
	SharedWith []SharedHolder `json:"shared_with"`
	SharedNote string         `json:"shared_note"`
}

// PayeeFeedItem is one person's details as Finance reads them.
type PayeeFeedItem struct {
	Seq int64 `json:"seq"`
	// EmployeeNo carries the person's number for both kinds: a casual worker's
	// worker_no when PayeeKind is "casual".
	PayeeKind     string    `json:"payeeKind"` // employee | casual
	EmployeeNo    string    `json:"employee_no"`
	EmployeeName  string    `json:"employee_name"`
	Ref           string    `json:"ref"`
	Active        bool      `json:"active"`
	Method        string    `json:"method"`
	BankName      string    `json:"bank_name"`
	Branch        string    `json:"branch"`
	AccountName   string    `json:"account_name"`
	AccountNumber string    `json:"account_number"`
	SwiftBIC      string    `json:"swift_bic"`
	Provider      string    `json:"provider"`
	Currency      string    `json:"currency"`
	ConfirmedAt   time.Time `json:"confirmed_at"`
}

// digitsOnly keeps a number's digits: a phone typed as +256 771 234 567.
func digitsOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
}

// compactAccount drops the spaces and dashes people type into an account number.
func compactAccount(s string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '\t' {
			return -1
		}
		return r
	}, strings.TrimSpace(s)))
}

var providerNames = map[string]string{"mtn": "MTN Mobile Money", "airtel": "Airtel Money"}

// clean checks and normalises what was typed; the reason is for the person typing.
func (in PayeeAccountInput) clean() (PayeeAccountInput, error) {
	in.Method = strings.ToLower(strings.TrimSpace(in.Method))
	in.AccountName = strings.TrimSpace(in.AccountName)
	in.Branch = strings.TrimSpace(in.Branch)
	in.SwiftBIC = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(in.SwiftBIC), " ", ""))
	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	if in.Currency == "" {
		in.Currency = "UGX"
	}
	if len(in.Currency) != 3 {
		return in, refuse("the currency is a three-letter code, like UGX")
	}
	if in.AccountName == "" {
		return in, refuse("give the name the account is held in")
	}
	if in.SwiftBIC != "" && len(in.SwiftBIC) != 8 && len(in.SwiftBIC) != 11 {
		return in, refuse("a SWIFT/BIC code is 8 or 11 characters")
	}
	switch in.Method {
	case "bank":
		in.BankName = strings.TrimSpace(in.BankName)
		in.Provider = ""
		in.AccountNumber = compactAccount(in.AccountNumber)
		if in.BankName == "" {
			return in, refuse("give the bank's name")
		}
		if n := len(in.AccountNumber); n < 5 || n > 34 {
			return in, refuse("an account number is 5 to 34 characters")
		}
	case "mobile_money":
		in.Provider = strings.ToLower(strings.TrimSpace(in.Provider))
		name, ok := providerNames[in.Provider]
		if !ok {
			return in, refuse("choose the mobile-money provider: MTN or Airtel")
		}
		in.BankName, in.Branch, in.SwiftBIC = name, "", ""
		in.AccountNumber = digitsOnly(in.AccountNumber)
		if n := len(in.AccountNumber); n < 9 || n > 15 {
			return in, refuse("a mobile-money number is 9 to 15 digits, like 0771234567")
		}
	default:
		return in, refuse("choose how this person is paid: bank or mobile money")
	}
	return in, nil
}

const payeeCols = `a.id, a.ref, COALESCE(e.employee_no, c.worker_no), COALESCE(TRIM(e.first_name || ' ' || e.last_name), c.name),
	CASE WHEN a.casual_id IS NULL THEN 'employee' ELSE 'casual' END, COALESCE(ce.employee_no, ''), COALESCE(b.ref, ''),
	a.method, a.bank_name, a.branch,
	a.account_name, COALESCE(a.account_enc, ''), COALESCE(a.account_number, ''),
	COALESCE(NULLIF(a.account_last4, ''), RIGHT(COALESCE(a.account_number, ''), 4)), a.swift_bic, a.provider, a.currency, a.status,
	a.entered_by_employee_no, COALESCE(TRIM(eb.first_name || ' ' || eb.last_name), ''),
	a.entered_at, a.decided_by_employee_no, COALESCE(TRIM(db.first_name || ' ' || db.last_name), ''),
	a.decided_at, a.decision_note, a.confirmed_at, a.shared_reason,
	(a.status IN ('pending', 'confirmed') AND a.account_hash <> '' AND EXISTS (SELECT 1 FROM erp_staff_payee_accounts o
		LEFT JOIN erp_casual_workers oc ON oc.id = o.casual_id
		WHERE o.id <> a.id AND o.status IN ('pending', 'confirmed') AND o.account_hash = a.account_hash
		AND COALESCE(o.employee_id, oc.employee_id, o.casual_id) IS DISTINCT FROM COALESCE(a.employee_id, c.employee_id, a.casual_id)))`

const payeeFrom = `FROM erp_staff_payee_accounts a LEFT JOIN erp_employees e ON e.id = a.employee_id
	LEFT JOIN erp_casual_workers c ON c.id = a.casual_id LEFT JOIN erp_employees ce ON ce.id = c.employee_id
	LEFT JOIN erp_staff_payee_batches b ON b.id = a.batch_id
	LEFT JOIN erp_employees eb ON eb.employee_no = a.entered_by_employee_no
	LEFT JOIN erp_employees db ON db.employee_no = NULLIF(a.decided_by_employee_no, '')`

// scanPayee reads payeeCols; the whole number is kept apart so a caller
// has to choose to expose it.
func scanPayee(row pgx.Row) (PayeeAccountFull, error) {
	var f PayeeAccountFull
	a := &f.PayeeAccount
	err := row.Scan(&a.ID, &a.Ref, &a.EmployeeNo, &a.EmployeeName, &a.PayeeKind, &a.linkedEmployeeNo, &a.BatchRef, &a.Method, &a.BankName, &a.Branch, &a.AccountName, &a.enc, &a.legacy, &a.AccountLast4,
		&a.SwiftBIC, &a.Provider, &a.Currency, &a.Status, &a.EnteredBy, &a.EnteredByName, &a.EnteredAt,
		&a.DecidedBy, &a.DecidedByName, &a.DecidedAt, &a.DecisionNote, &a.ConfirmedAt, &a.SharedReason, &a.SharedNumber)
	if a.AccountLast4 != "" {
		a.AccountNumber = "****" + a.AccountLast4
	}
	return f, err
}

func payeeEvent(ctx context.Context, q querier, id uuid.UUID, action, actor, note string) error {
	_, err := q.Exec(ctx, `INSERT INTO erp_staff_payee_events (account_id, action, actor_employee_no, note) VALUES ($1, $2, $3, $4)`,
		id, action, actor, note)
	return err
}

// payeeWho is who details are for: an employee, or a casual worker.
type payeeWho struct {
	casual bool
	id     uuid.UUID
	no     string
}

// column is the account column that holds who is paid. It is one of two fixed
// words, never typed.
func (w payeeWho) column() string {
	if w.casual {
		return "casual_id"
	}
	return "employee_id"
}

// insertPayee records details waiting to be confirmed, inside a transaction
// that already holds a lock on the person. One change waits at a time, and
// the details already confirmed are refused as no change. The number is sealed
// before it touches the database; only its last four and a keyed fingerprint
// are kept beside it.
func (s *Store) insertPayee(ctx context.Context, tx pgx.Tx, who payeeWho, in PayeeAccountInput, actorNo string, batchID *uuid.UUID, note string) (uuid.UUID, error) {
	keys, err := s.payeeKeyring(false)
	if err != nil {
		return uuid.Nil, err
	}
	var waiting string
	err = tx.QueryRow(ctx, `SELECT ref FROM erp_staff_payee_accounts WHERE `+who.column()+` = $1 AND status = 'pending'`, who.id).Scan(&waiting)
	if err == nil {
		return uuid.Nil, refuse("%s is already waiting to be confirmed; have it confirmed or withdraw it first", waiting)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	// "The same details" is judged on the fingerprint, under every key held, so
	// nothing is opened.
	var same bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_staff_payee_accounts WHERE `+who.column()+` = $1 AND status = 'confirmed'
		AND method = $2 AND bank_name = $3 AND branch = $4 AND account_name = $5 AND (account_hash = ANY($6) OR account_number = $10)
		AND swift_bic = $7 AND provider = $8 AND currency = $9)`, who.id, in.Method, in.BankName, in.Branch, in.AccountName,
		keys.Hashes(in.AccountNumber), in.SwiftBIC, in.Provider, in.Currency, in.AccountNumber).Scan(&same); err != nil {
		return uuid.Nil, err
	}
	if same {
		return uuid.Nil, refuse("these are the details already confirmed for this person")
	}
	ref, err := nextRef(ctx, tx, "PAYEE")
	if err != nil {
		return uuid.Nil, err
	}
	var emp, cas *uuid.UUID
	if who.casual {
		cas = &who.id
	} else {
		emp = &who.id
	}
	id := uuid.New()
	sealed, err := keys.Encrypt(in.AccountNumber, id.String())
	if err != nil {
		return uuid.Nil, err
	}
	last4 := in.AccountNumber
	if len(last4) > 4 {
		last4 = last4[len(last4)-4:]
	}
	if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_payee_accounts (id, ref, employee_id, casual_id, batch_id, method, bank_name, branch,
		account_name, account_enc, account_last4, account_hash, swift_bic, provider, currency, entered_by_employee_no)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`, id, ref, emp, cas, batchID, in.Method, in.BankName,
		in.Branch, in.AccountName, sealed, last4, keys.Hash(in.AccountNumber), in.SwiftBIC, in.Provider, in.Currency, actorNo); err != nil {
		return uuid.Nil, err
	}
	return id, payeeEvent(ctx, tx, id, "entered", actorNo, note)
}

// reveal opens the whole number for a caller that may show it: the confirmer's
// review and Finance's feed, nowhere else.
func (s *Store) reveal(f *PayeeAccountFull) error {
	if f.enc == "" {
		f.FullAccountNumber = f.legacy
		return nil
	}
	keys, err := s.payeeKeyring(true)
	if err != nil {
		return err
	}
	n, err := keys.Decrypt(f.enc, f.ID.String())
	if err != nil {
		return fmt.Errorf("the number of %s cannot be opened: %w", f.Ref, err)
	}
	f.FullAccountNumber = n
	return nil
}

// withHolders opens the number and lists who else holds it, for the confirmer.
func (s *Store) withHolders(ctx context.Context, q querier, f *PayeeAccountFull) error {
	if err := s.reveal(f); err != nil {
		return err
	}
	h, err := s.sharedHolders(ctx, q, *f)
	if err != nil {
		return err
	}
	f.SharedWith, f.SharedNote = h, sharedNote(h)
	f.SharedNumber = len(h) > 0
	return nil
}

func payeeByID(ctx context.Context, q querier, id uuid.UUID) (PayeeAccountFull, error) {
	return scanPayee(q.QueryRow(ctx, `SELECT `+payeeCols+` `+payeeFrom+` WHERE a.id = $1`, id))
}

// EnterPayeeAccount records new details for a person, waiting for somebody
// else to confirm them. Until then nothing about the person's pay changes.
func (s *Store) EnterPayeeAccount(ctx context.Context, employeeNo string, in PayeeAccountInput, actorNo string) (PayeeAccount, error) {
	if strings.TrimSpace(actorNo) == "" {
		return PayeeAccount{}, ErrForbidden
	}
	if _, err := s.payeeKeyring(false); err != nil {
		return PayeeAccount{}, err
	}
	in, err := in.clean()
	if err != nil {
		return PayeeAccount{}, err
	}
	var out PayeeAccount
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		who := payeeWho{no: strings.TrimSpace(employeeNo)}
		if err := tx.QueryRow(ctx, `SELECT id FROM erp_employees WHERE employee_no = $1 FOR UPDATE`, who.no).Scan(&who.id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		id, err := s.insertPayee(ctx, tx, who, in, actorNo, nil, "")
		if err != nil {
			return err
		}
		f, err := payeeByID(ctx, tx, id)
		out = f.PayeeAccount
		return err
	})
	return out, err
}

// casualPayee finds a casual worker by number and locks them. Only somebody
// still working is paid to: a worker moved to a contract has an employee
// record, and the details go there.
func casualPayee(ctx context.Context, tx pgx.Tx, workerNo string) (payeeWho, string, error) {
	who := payeeWho{casual: true, no: strings.TrimSpace(workerNo)}
	var status, site string
	if err := tx.QueryRow(ctx, `SELECT id, status, site FROM erp_casual_workers WHERE worker_no = $1 FOR UPDATE`, who.no).Scan(&who.id, &status, &site); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return who, "", ErrNotFound
		}
		return who, "", err
	}
	switch status {
	case "converted":
		return who, site, refuse("%s has been moved to a contract; enter the details on their staff record", who.no)
	case "ended":
		return who, site, refuse("%s has left; there is nobody to pay", who.no)
	}
	return who, site, nil
}

// EnterCasualPayeeAccount is EnterPayeeAccount for a casual worker, by worker_no.
func (s *Store) EnterCasualPayeeAccount(ctx context.Context, workerNo string, in PayeeAccountInput, actorNo string, scope PayeeScope) (PayeeAccount, error) {
	if strings.TrimSpace(actorNo) == "" {
		return PayeeAccount{}, ErrForbidden
	}
	if _, err := s.payeeKeyring(false); err != nil {
		return PayeeAccount{}, err
	}
	in, err := in.clean()
	if err != nil {
		return PayeeAccount{}, err
	}
	var out PayeeAccount
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		who, site, err := casualPayee(ctx, tx, workerNo)
		if err != nil {
			return err
		}
		if err := scope.allows(who.no, site); err != nil {
			return err
		}
		id, err := s.insertPayee(ctx, tx, who, in, actorNo, nil, "")
		if err != nil {
			return err
		}
		f, err := payeeByID(ctx, tx, id)
		out = f.PayeeAccount
		return err
	})
	return out, err
}

// ListPayeeAccounts is a person's details with their history (personNo set,
// and kind "employee" or "casual" to say whose number it is), or everybody's
// with one status, masked either way.
func (s *Store) ListPayeeAccounts(ctx context.Context, kind, personNo, status string) ([]PayeeAccount, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+payeeCols+` `+payeeFrom+`
		WHERE ($1 = '' OR COALESCE(e.employee_no, c.worker_no) = $1)
		  AND ($3 = '' OR CASE WHEN a.casual_id IS NULL THEN 'employee' ELSE 'casual' END = $3) AND ($2 = '' OR a.status = $2)
		ORDER BY a.entered_at DESC, a.ref DESC LIMIT 500`, strings.TrimSpace(personNo), strings.TrimSpace(status), kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PayeeAccount{}
	for rows.Next() {
		f, err := scanPayee(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f.PayeeAccount)
	}
	return out, rows.Err()
}

func (s *Store) payeeForUpdate(ctx context.Context, q querier, id uuid.UUID) (PayeeAccountFull, error) {
	f, err := scanPayee(q.QueryRow(ctx, `SELECT `+payeeCols+` `+payeeFrom+` WHERE a.id = $1 FOR UPDATE OF a`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

// confirmerConflict is why a person may not look at or decide on details: they
// entered them, or they are the person paid. "" when they may.
func confirmerConflict(a PayeeAccount, actorNo string) string {
	switch {
	case sameNo(a.EnteredBy, actorNo):
		return "somebody other than who entered these details has to confirm them"
	case a.PayeeKind == "employee" && sameNo(a.EmployeeNo, actorNo), sameNo(a.linkedEmployeeNo, actorNo):
		return "you cannot confirm your own payment details"
	}
	return ""
}

// ReviewPayeeAccount gives the confirmer the whole number to check against
// what the payee gave HR. It is the only HR answer that carries one, it is
// refused to who entered them and to the payee, and each look is recorded.
func (s *Store) ReviewPayeeAccount(ctx context.Context, id uuid.UUID, actorNo string) (PayeeAccountFull, error) {
	if strings.TrimSpace(actorNo) == "" {
		return PayeeAccountFull{}, ErrForbidden
	}
	var out PayeeAccountFull
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		f, err := s.payeeForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if f.Status != "pending" {
			return refuse("these details are not waiting to be confirmed")
		}
		if why := confirmerConflict(f.PayeeAccount, actorNo); why != "" {
			return refuse("%s", why)
		}
		if err := s.withHolders(ctx, tx, &f); err != nil {
			return err
		}
		out = f
		note := ""
		if f.SharedNumber {
			note = "number also held by someone else"
		}
		return payeeEvent(ctx, tx, id, "reviewed", actorNo, note)
	})
	return out, err
}

// decideLocked confirms or turns down details already locked and checked: the
// writes and the history, without telling anybody.
func decideLocked(ctx context.Context, tx pgx.Tx, f PayeeAccountFull, approve bool, note, sharedReason, actorNo string) error {
	id := f.ID
	action := "rejected"
	if approve {
		action = "confirmed"
		// The set it replaces is kept, as superseded.
		if _, err := tx.Exec(ctx, `UPDATE erp_staff_payee_accounts SET status = 'superseded'
			WHERE status = 'confirmed' AND ((employee_id IS NOT NULL AND employee_id = (SELECT employee_id FROM erp_staff_payee_accounts WHERE id = $1))
			  OR (casual_id IS NOT NULL AND casual_id = (SELECT casual_id FROM erp_staff_payee_accounts WHERE id = $1)))`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_staff_payee_accounts SET status = 'confirmed', decided_by_employee_no = $2,
			decided_at = NOW(), confirmed_at = NOW(), decision_note = $3, shared_reason = $4, seq = nextval('erp_staff_payee_feed_seq') WHERE id = $1`,
			id, actorNo, note, sharedReason); err != nil {
			return err
		}
		if sharedReason != "" {
			if err := payeeEvent(ctx, tx, id, "confirmed_shared_number", actorNo, sharedReason); err != nil {
				return err
			}
		}
	} else if _, err := tx.Exec(ctx, `UPDATE erp_staff_payee_accounts SET status = 'rejected', decided_by_employee_no = $2,
		decided_at = NOW(), decision_note = $3 WHERE id = $1`, id, actorNo, note); err != nil {
		return err
	}
	return payeeEvent(ctx, tx, id, action, actorNo, note)
}

// DecidePayeeAccount confirms or turns down details. Confirming makes them the
// person's details from now on (the confirmed set they replace is kept as
// superseded) and gives them the number Finance reads by.
func (s *Store) DecidePayeeAccount(ctx context.Context, id uuid.UUID, approve bool, note, sharedReason, actorNo string) (PayeeAccount, error) {
	note, sharedReason = strings.TrimSpace(note), strings.TrimSpace(sharedReason)
	if strings.TrimSpace(actorNo) == "" {
		return PayeeAccount{}, ErrForbidden
	}
	if !approve && note == "" {
		return PayeeAccount{}, refuse("say why, so whoever entered them knows what to correct")
	}
	if approve {
		if _, err := s.payeeKeyring(false); err != nil {
			return PayeeAccount{}, err
		}
	}
	var out PayeeAccount
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		f, err := s.payeeForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if f.Status != "pending" {
			return refuse("these details have already been decided")
		}
		if why := confirmerConflict(f.PayeeAccount, actorNo); why != "" {
			return refuse("%s", why)
		}
		reason := ""
		if approve {
			if err := s.withHolders(ctx, tx, &f); err != nil {
				return err
			}
			if f.SharedNumber {
				if sharedReason == "" {
					return refuse("%s; say why that is right in sharedReason, or send these details back", sharedNote(f.SharedWith))
				}
				reason = sharedReason
			}
		}
		if err := decideLocked(ctx, tx, f, approve, note, reason, actorNo); err != nil {
			return err
		}
		if p, err := findStaffer(ctx, tx, f.EnteredBy); err == nil {
			title := "Payment details for " + f.EmployeeName + " were confirmed"
			if !approve {
				title = "Payment details for " + f.EmployeeName + " were sent back: " + note
			}
			if err := notice(ctx, tx, p.id, title, "/payee-accounts"); err != nil {
				return err
			}
		}
		got, err := payeeByID(ctx, tx, id)
		out = got.PayeeAccount
		return err
	})
	return out, err
}

// WithdrawPayeeAccount takes back details still waiting to be confirmed.
func (s *Store) WithdrawPayeeAccount(ctx context.Context, id uuid.UUID, actorNo string, scope PayeeScope) (PayeeAccount, error) {
	var out PayeeAccount
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		f, err := s.payeeForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.scopeOfAccount(ctx, tx, f.PayeeAccount, scope); err != nil {
			return err
		}
		if f.Status != "pending" {
			return refuse("these details are not waiting any more")
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_staff_payee_accounts SET status = 'withdrawn', decided_by_employee_no = $2,
			decided_at = NOW(), decision_note = 'Withdrawn' WHERE id = $1`, id, actorNo); err != nil {
			return err
		}
		if err := payeeEvent(ctx, tx, id, "withdrawn", actorNo, ""); err != nil {
			return err
		}
		got, err := payeeByID(ctx, tx, id)
		out = got.PayeeAccount
		return err
	})
	return out, err
}

// RetirePayeeAccount stops paying to confirmed details (the person left, the
// account was closed). Finance hears it like any change and then has nowhere
// to pay the person until new details are confirmed. One person may do it:
// it can only stop a payment, never send one somewhere new.
func (s *Store) RetirePayeeAccount(ctx context.Context, id uuid.UUID, note, actorNo string) (PayeeAccount, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return PayeeAccount{}, refuse("say why these details are no longer used")
	}
	var out PayeeAccount
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		f, err := s.payeeForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if f.Status != "confirmed" {
			return refuse("only confirmed details can be retired")
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_staff_payee_accounts SET status = 'retired', seq = nextval('erp_staff_payee_feed_seq'),
			decision_note = $2 WHERE id = $1`, id, note); err != nil {
			return err
		}
		if err := payeeEvent(ctx, tx, id, "retired", actorNo, note); err != nil {
			return err
		}
		got, err := payeeByID(ctx, tx, id)
		out = got.PayeeAccount
		return err
	})
	return out, err
}

// ResendPayeeAccounts is the backfill: every confirmed set gets a new number,
// so a Finance that has lost its copy, or started reading after details were
// confirmed, reads them all again. Finance upserts, so a resend of what it
// already has changes nothing there.
func (s *Store) ResendPayeeAccounts(ctx context.Context, actorNo string) (int, error) {
	var n int
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE erp_staff_payee_accounts a SET seq = nextval('erp_staff_payee_feed_seq')
			FROM (SELECT id FROM erp_staff_payee_accounts WHERE status = 'confirmed' ORDER BY confirmed_at, id) o WHERE a.id = o.id`)
		if err != nil {
			return err
		}
		n = int(tag.RowsAffected())
		_, err = tx.Exec(ctx, `INSERT INTO erp_staff_payee_events (account_id, action, actor_employee_no, note)
			SELECT id, 'resent', $1, '' FROM erp_staff_payee_accounts WHERE status = 'confirmed'`, actorNo)
		return err
	})
	return n, err
}

// FinancePayees is what Finance reads: confirmed details, and details retired
// since, after a number and oldest first. Superseded sets never go out: the
// set that replaced them did. Empty while the feed is off.
func (s *Store) FinancePayees(ctx context.Context, after int64, limit int) ([]PayeeFeedItem, error) {
	out := []PayeeFeedItem{}
	if !s.staffPayeeSync {
		return out, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	if _, err := s.payeeKeyring(true); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, COALESCE(a.account_enc, ''), COALESCE(a.account_number, ''), a.seq, CASE WHEN a.casual_id IS NULL THEN 'employee' ELSE 'casual' END, COALESCE(e.employee_no, c.worker_no),
		       COALESCE(TRIM(e.first_name || ' ' || e.last_name), c.name), a.ref, a.status = 'confirmed', a.method, a.bank_name,
		       a.branch, a.account_name, a.swift_bic, a.provider, a.currency, a.confirmed_at
		FROM erp_staff_payee_accounts a LEFT JOIN erp_employees e ON e.id = a.employee_id
		LEFT JOIN erp_casual_workers c ON c.id = a.casual_id
		WHERE a.seq > $1 AND a.status IN ('confirmed', 'retired') ORDER BY a.seq LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i PayeeFeedItem
		f := PayeeAccountFull{}
		if err := rows.Scan(&f.ID, &f.enc, &f.legacy, &i.Seq, &i.PayeeKind, &i.EmployeeNo, &i.EmployeeName, &i.Ref, &i.Active, &i.Method, &i.BankName, &i.Branch,
			&i.AccountName, &i.SwiftBIC, &i.Provider, &i.Currency, &i.ConfirmedAt); err != nil {
			return nil, err
		}
		f.Ref = i.Ref
		if err := s.reveal(&f); err != nil {
			return nil, err
		}
		i.AccountNumber = f.FullAccountNumber
		out = append(out, i)
	}
	return out, rows.Err()
}

// EncryptPayeeAccounts is the one-off, run at every boot once the key is set
// and harmless to repeat: it seals any number still held in the clear (rows
// from before sealing), and re-seals numbers sealed under a previous key, with
// the fingerprint under the current one. Nothing it handles is logged. It
// returns how many rows it sealed and how many it re-sealed.
func (s *Store) EncryptPayeeAccounts(ctx context.Context) (sealed, resealed int, err error) {
	keys, err := s.payeeKeyring(false)
	if err != nil {
		return 0, 0, err
	}
	rows, err := s.pool.Query(ctx, `SELECT id FROM erp_staff_payee_accounts
		WHERE (account_number IS NOT NULL AND account_number <> '') OR (account_enc IS NOT NULL AND account_enc NOT LIKE $1)
		ORDER BY id`, keys.CurrentID()+":%")
	if err != nil {
		return 0, 0, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	var first error
	failed := 0
	for _, id := range ids {
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			var enc, legacy string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(account_enc, ''), COALESCE(account_number, '') FROM erp_staff_payee_accounts WHERE id = $1 FOR UPDATE`, id).Scan(&enc, &legacy); err != nil {
				return err
			}
			plain, wasClear := legacy, legacy != ""
			if !wasClear {
				if keys.IsCurrent(enc) {
					return nil
				}
				var err error
				if plain, err = keys.Decrypt(enc, id.String()); err != nil {
					return fmt.Errorf("account %s: %w", id, err)
				}
			}
			now, err := keys.Encrypt(plain, id.String())
			if err != nil {
				return err
			}
			last4 := plain
			if len(last4) > 4 {
				last4 = last4[len(last4)-4:]
			}
			if _, err := tx.Exec(ctx, `UPDATE erp_staff_payee_accounts SET account_enc = $2, account_last4 = $3, account_hash = $4, account_number = NULL WHERE id = $1`,
				id, now, last4, keys.Hash(plain)); err != nil {
				return err
			}
			if wasClear {
				sealed++
			} else {
				resealed++
			}
			return nil
		})
		if err != nil && first == nil {
			first = err
		}
		if err != nil {
			failed++
		}
	}
	if failed > 0 {
		// The rest were done; these stay as they were. A key somebody dropped too soon.
		return sealed, resealed, fmt.Errorf("%d rows could not be sealed (first: %w)", failed, first)
	}
	return sealed, resealed, nil
}

// PayeeClearRows is how many rows still hold a number in the clear: for a boot
// warning when the key is not set.
func (s *Store) PayeeClearRows(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM erp_staff_payee_accounts WHERE account_number IS NOT NULL AND account_number <> ''`).Scan(&n)
	return n, err
}
