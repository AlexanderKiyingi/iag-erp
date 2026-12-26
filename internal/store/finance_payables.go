package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Staff money HR approves is paid by Finance (decision 2026-12-21), the way
// SAP, Workday and Odoo do it: HR approves, Finance owes and pays.
//
// With the switch on, an approval that used to leave a request "to pay" on
// HR's Pay desk instead hands Finance one row per person in
// erp_finance_payables, in the same transaction. Finance reads the new rows
// with its own service login, books what it owes, pays from its bank or till
// and tells HR, which then marks the request paid. HR's Pay desk stops paying.
//
// What goes over: expense claims, trips and allowances once fully approved;
// advances and loans once granted (HR used to have no pay step for those at
// all); casual wages once a day is approved; and a trip's accounts, which turn
// travel money into expense with nothing to pay.

// SetStaffPaymentsInFinance switches the hand-over on. Called once at boot.
func (s *Store) SetStaffPaymentsInFinance(on bool) { s.staffPaymentsInFinance.Store(on) }

// StaffPaymentsInFinance reports whether Finance pays staff money.
func (s *Store) StaffPaymentsInFinance() bool { return s.staffPaymentsInFinance.Load() }

// errPaidInFinance refuses paying on HR's Pay desk once Finance pays.
func errPaidInFinance() error {
	return refuse("Finance pays this now, in the Finance app")
}

// approverUserIDs is the sign-ins of everybody who approved request r, for
// Finance to refuse a payment by any of them.
const approverUserIDs = `COALESCE(ARRAY(SELECT DISTINCT ae.user_id FROM erp_staff_request_events ev
	JOIN erp_employees ae ON ae.employee_no = ev.actor_employee_no
	WHERE ev.request_id = r.id AND ev.action IN ('approved', 'accounts_accepted') AND ae.user_id IS NOT NULL), '{}')`

// handOver writes what a request's move gives Finance to pay. It runs inside
// requestMoved, after the move, so the approval being recorded counts among
// the approvers. A row already handed over is left as it is.
func (s *Store) handOver(ctx context.Context, tx pgx.Tx, id uuid.UUID, action, to string) error {
	var kind string
	if err := tx.QueryRow(ctx, `SELECT kind FROM erp_staff_requests WHERE id = $1`, id).Scan(&kind); err != nil {
		return err
	}
	switch {
	case action == "accounts_accepted":
		return handOverTripAccounts(ctx, tx, id)
	case to == stageToPay:
		return handOverToPay(ctx, tx, id, kind)
	case to == stageApproved && (kind == "advance" || kind == "loan"):
		return handOverAdvance(ctx, tx, id, kind)
	}
	return nil
}

// handOverToPay: an expense or trip is one row for whoever asked; an allowance
// is a row per person on it, employees and casual workers alike.
func handOverToPay(ctx context.Context, tx pgx.Tx, id uuid.UUID, kind string) error {
	switch kind {
	case "expense", "trip":
		var amount, travel float64
		var details []byte
		if err := tx.QueryRow(ctx, `SELECT amount, details FROM erp_staff_requests WHERE id = $1`, id).Scan(&amount, &details); err != nil {
			return err
		}
		if kind == "trip" {
			var d map[string]any
			_ = json.Unmarshal(details, &d)
			travel, _ = d["travel"].(float64)
			travel = math.Min(math.Max(travel, 0), amount)
		}
		// A trip's travel money is an advance, to be accounted for; the per
		// diem is the traveller's to spend.
		_, err := tx.Exec(ctx, `
			INSERT INTO erp_finance_payables (key, kind, request_id, reference, title, payee_name, employee_no, payee_user_id,
			       department, category, taxable, expense, advance, payable, approver_user_ids)
			SELECT r.request_no, r.kind, r.id, r.request_no, r.title, TRIM(e.first_name || ' ' || e.last_name), e.employee_no, e.user_id,
			       COALESCE(d.code, ''), r.kind, r.taxable, r.amount - $2, $2, r.amount, `+approverUserIDs+`
			FROM erp_staff_requests r JOIN erp_employees e ON e.id = r.employee_id
			LEFT JOIN erp_departments d ON d.id = e.department_id
			WHERE r.id = $1 AND r.amount > 0
			ON CONFLICT (key) DO NOTHING`, id, travel)
		return err
	case "allowance":
		_, err := tx.Exec(ctx, `
			INSERT INTO erp_finance_payables (key, kind, request_id, casual_id, reference, title, payee_name, employee_no, worker_no,
			       payee_user_id, department, category, taxable, expense, payable, approver_user_ids)
			SELECT r.request_no || ':' || COALESCE(le.employee_no, cw.worker_no), 'allowance', r.id, l.casual_id, r.request_no, r.title,
			       COALESCE(TRIM(le.first_name || ' ' || le.last_name), cw.name), COALESCE(le.employee_no, ''), COALESCE(cw.worker_no, ''),
			       le.user_id, COALESCE(ld.code, cd.code, ''), COALESCE(NULLIF(r.details->>'basis', ''), 'allowance'), r.taxable,
			       l.amount, l.amount, `+approverUserIDs+`
			FROM erp_staff_requests r JOIN erp_staff_request_lines l ON l.request_id = r.id
			LEFT JOIN erp_employees le ON le.id = l.employee_id LEFT JOIN erp_departments ld ON ld.id = le.department_id
			LEFT JOIN erp_casual_workers cw ON cw.id = l.casual_id LEFT JOIN erp_departments cd ON cd.id = cw.department_id
			WHERE r.id = $1 AND l.amount > 0
			ON CONFLICT (key) DO NOTHING`, id)
		return err
	}
	return nil
}

// handOverAdvance: money lent is owed back to the company until salary repays it.
func handOverAdvance(ctx context.Context, tx pgx.Tx, id uuid.UUID, kind string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO erp_finance_payables (key, kind, request_id, reference, title, payee_name, employee_no, payee_user_id,
		       department, category, advance, payable, approver_user_ids, note)
		SELECT r.request_no, $2, r.id, r.request_no, r.title, TRIM(e.first_name || ' ' || e.last_name), e.employee_no, e.user_id,
		       COALESCE(d.code, ''), $2, r.amount, r.amount, `+approverUserIDs+`,
		       CASE WHEN r.details ? 'monthly' THEN 'Repaid at ' || (r.details->>'monthly') || ' a month' ELSE '' END
		FROM erp_staff_requests r JOIN erp_employees e ON e.id = r.employee_id
		LEFT JOIN erp_departments d ON d.id = e.department_id
		WHERE r.id = $1 AND r.amount > 0
		ON CONFLICT (key) DO NOTHING`, id, kind)
	return err
}

// handOverTripAccounts turns what was spent of the travel money into expense.
// Money spent beyond it is a new expense request of its own; money not spent
// stays owed: taken off salary, or handed back to Finance in cash.
func handOverTripAccounts(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT accounts FROM erp_staff_requests WHERE id = $1`, id).Scan(&raw); err != nil {
		return err
	}
	var acc TripAccounts
	if len(raw) == 0 || json.Unmarshal(raw, &acc) != nil {
		return nil
	}
	cleared := math.Min(acc.Spent, acc.Given)
	note := ""
	if left := acc.Given - acc.Spent; left > 0 {
		if acc.Returned {
			note = "Unspent travel money handed back in cash: " + formatMoney(left)
		} else {
			note = "Unspent travel money taken off salary: " + formatMoney(left)
		}
	}
	if cleared <= 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO erp_finance_payables (key, kind, request_id, reference, title, payee_name, employee_no, payee_user_id,
		       department, category, expense, clear_advance, approver_user_ids, note)
		SELECT r.request_no || ':accounts', 'trip_accounts', r.id, r.request_no, r.title, TRIM(e.first_name || ' ' || e.last_name),
		       e.employee_no, e.user_id, COALESCE(d.code, ''), 'trip', $2, $2, `+approverUserIDs+`, $3
		FROM erp_staff_requests r JOIN erp_employees e ON e.id = r.employee_id
		LEFT JOIN erp_departments d ON d.id = e.department_id
		WHERE r.id = $1
		ON CONFLICT (key) DO NOTHING`, id, cleared, note)
	return err
}

func formatMoney(v float64) string {
	return strconv.FormatFloat(math.Round(v), 'f', 0, 64)
}

// handOverCasualDays hands Finance the approved, unpaid casual days: of one
// date, or (day nil) all of them. Whoever recorded or approved a day may not
// pay it.
func handOverCasualDays(ctx context.Context, q querier, day *time.Time) error {
	_, err := q.Exec(ctx, `
		INSERT INTO erp_finance_payables (key, kind, casual_id, work_date, reference, title, payee_name, worker_no,
		       department, category, expense, payable, approver_user_ids)
		SELECT 'CW:' || c.worker_no || ':' || x.work_date, 'casual_wages', c.id, x.work_date, c.worker_no,
		       'Casual wages ' || to_char(x.work_date, 'FMDD Mon YYYY'), c.name, c.worker_no, COALESCE(d.code, ''), 'casual_wages',
		       x.amount, x.amount,
		       COALESCE(ARRAY(SELECT e.user_id FROM erp_employees e
		         WHERE e.employee_no IN (x.approved_by_employee_no, x.recorded_by_employee_no) AND e.user_id IS NOT NULL), '{}')
		FROM erp_casual_days x JOIN erp_casual_workers c ON c.id = x.casual_id
		LEFT JOIN erp_departments d ON d.id = c.department_id
		WHERE x.approved_at IS NOT NULL AND x.voucher_id IS NULL AND x.finance_payment_no = '' AND x.amount > 0
		  AND ($1::date IS NULL OR x.work_date = $1)
		ON CONFLICT (key) DO NOTHING`, day)
	return err
}

// HandOverWaiting hands Finance what was waiting on HR's Pay desk when the
// switch went on: requests ready to pay and approved casual days. Advances and
// loans granted before then are left out: HR had no pay step for them, so they
// were paid outside it and handing them over could pay them twice. Running it
// again changes nothing.
func (s *Store) HandOverWaiting(ctx context.Context) (int, error) {
	if !s.StaffPaymentsInFinance() {
		return 0, nil
	}
	var before, after int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM erp_finance_payables`).Scan(&before); err != nil {
		return 0, err
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.kind FROM erp_staff_requests r
			WHERE r.stage = 'to_pay' AND r.voucher_id IS NULL
			  AND NOT EXISTS (SELECT 1 FROM erp_finance_payables p WHERE p.request_id = r.id)`)
		if err != nil {
			return err
		}
		type waiting struct {
			id   uuid.UUID
			kind string
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (waiting, error) {
			var w waiting
			return w, row.Scan(&w.id, &w.kind)
		})
		if err != nil {
			return err
		}
		for _, w := range list {
			if err := handOverToPay(ctx, tx, w.id, w.kind); err != nil {
				return err
			}
		}
		return handOverCasualDays(ctx, tx, nil)
	})
	if err != nil {
		return 0, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM erp_finance_payables`).Scan(&after); err != nil {
		return 0, err
	}
	return after - before, nil
}

// FinancePayables is what HR has handed Finance after a number, oldest first.
func (s *Store) FinancePayables(ctx context.Context, after int64, limit int) (json.RawMessage, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	return jsonRows(ctx, s.pool, `
		SELECT seq, key, kind, reference, title, payee_name, employee_no, worker_no, payee_user_id, department, category,
		       taxable, expense, advance, clear_advance, payable, currency, approver_user_ids, note, created_at,
		       payment_no, paid_on
		FROM erp_finance_payables WHERE seq > $1 ORDER BY seq LIMIT $2`, after, limit)
}

// FinancePaidInput is Finance saying what one payment of its paid.
type FinancePaidInput struct {
	PaymentNo string   `json:"payment_no"`
	PaidOn    string   `json:"paid_on"`
	Method    string   `json:"method"`
	Keys      []string `json:"keys"`
}

// RecordFinancePayment marks what Finance paid. A request is paid once every
// person on it is; a trip then waits for its accounts, as before. Saying the
// same payment again changes nothing; a row another payment already paid is
// refused.
func (s *Store) RecordFinancePayment(ctx context.Context, in FinancePaidInput) (int, error) {
	in.PaymentNo = strings.TrimSpace(in.PaymentNo)
	day, err := parseDay(in.PaidOn)
	if err != nil || in.PaymentNo == "" || len(in.Keys) == 0 || len(in.Keys) > 1000 {
		return 0, ErrBadInput
	}
	marked := 0
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		requests := map[uuid.UUID]bool{}
		for _, key := range in.Keys {
			var request, casual *uuid.UUID
			var workDate *time.Time
			var already string
			err := tx.QueryRow(ctx, `SELECT request_id, casual_id, work_date, payment_no FROM erp_finance_payables
				WHERE key = $1 AND payable > 0 FOR UPDATE`, key).Scan(&request, &casual, &workDate, &already)
			if errors.Is(err, pgx.ErrNoRows) {
				return refuse("%s is not something HR handed Finance to pay", key)
			}
			if err != nil {
				return err
			}
			if already != "" {
				if already != in.PaymentNo {
					return refuse("%s was already paid on %s", key, already)
				}
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE erp_finance_payables SET payment_no = $2, paid_on = $3, paid_method = $4, paid_at = NOW()
				WHERE key = $1`, key, in.PaymentNo, day, strings.TrimSpace(in.Method)); err != nil {
				return err
			}
			marked++
			if casual != nil && workDate != nil {
				if _, err := tx.Exec(ctx, `UPDATE erp_casual_days SET finance_payment_no = $3 WHERE casual_id = $1 AND work_date = $2`,
					*casual, *workDate, in.PaymentNo); err != nil {
					return err
				}
			}
			if request != nil {
				requests[*request] = true
			}
		}
		for id := range requests {
			if err := s.requestPaidByFinance(ctx, tx, id, in.PaymentNo, day); err != nil {
				return err
			}
		}
		return nil
	})
	return marked, err
}

func (s *Store) requestPaidByFinance(ctx context.Context, tx pgx.Tx, id uuid.UUID, paymentNo string, day time.Time) error {
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_finance_payables
		WHERE request_id = $1 AND payable > 0 AND payment_no = '')`, id).Scan(&open); err != nil || open {
		return err
	}
	var stage, ref string
	var owner uuid.UUID
	if err := tx.QueryRow(ctx, `UPDATE erp_staff_requests SET paid_on = COALESCE(paid_on, $2), finance_payment_no = $3
		WHERE id = $1 RETURNING stage, request_no, employee_id`, id, day, paymentNo).Scan(&stage, &ref, &owner); err != nil {
		return err
	}
	if stage == stageToPay {
		return s.requestMoved(ctx, tx, id, "paid", stage, stagePaid, "Paid by Finance, "+paymentNo, "")
	}
	// An advance or loan stays granted; the person hears it has been paid.
	return notice(ctx, tx, &owner, ref+" has been paid", "/requests?id="+ref)
}

// PastVouchers is what HR paid on its own Pay desk since a day, a line per
// person and item, for Finance to see what never reached its books.
func (s *Store) PastVouchers(ctx context.Context, since time.Time) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `
		SELECT v.voucher_no, v.method, v.paid_on, v.total,
		       COALESCE(TRIM(pb.first_name || ' ' || pb.last_name), '') AS paid_by,
		       (SELECT COALESCE(json_agg(p ORDER BY p.reference, p.name), '[]') FROM (
		         SELECT r.request_no AS reference, r.kind, r.title,
		                COALESCE(TRIM(le.first_name || ' ' || le.last_name), cw.name) AS name,
		                COALESCE(ld.code, cd.code, '') AS department, COALESCE(l.amount, r.amount) AS amount
		         FROM erp_staff_requests r
		         LEFT JOIN erp_staff_request_lines l ON l.request_id = r.id
		         LEFT JOIN erp_casual_workers cw ON cw.id = l.casual_id LEFT JOIN erp_departments cd ON cd.id = cw.department_id
		         LEFT JOIN erp_employees le ON le.id = CASE WHEN l.id IS NULL THEN r.employee_id ELSE l.employee_id END
		         LEFT JOIN erp_departments ld ON ld.id = le.department_id
		         WHERE r.voucher_id = v.id
		         UNION ALL
		         SELECT cw.worker_no, 'casual_wages', 'Casual wages', cw.name, COALESCE(cd.code, ''), SUM(x.amount)
		         FROM erp_casual_days x JOIN erp_casual_workers cw ON cw.id = x.casual_id
		         LEFT JOIN erp_departments cd ON cd.id = cw.department_id
		         WHERE x.voucher_id = v.id GROUP BY cw.id, cd.code) p) AS lines
		FROM erp_payment_vouchers v LEFT JOIN erp_employees pb ON pb.employee_no = v.paid_by_employee_no
		WHERE v.paid_on >= $1 ORDER BY v.paid_on, v.voucher_no`, since)
}
