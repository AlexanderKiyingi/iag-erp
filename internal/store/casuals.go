package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Casual workers: paid by the day or by the piece, approved day by day, and for
// no longer than six months before they need a contract.

// CasualScope is what one reader may see of casual workers. Pay is whether
// they see rates and money: a daily rate is a pay figure. Departments narrows
// them to the departments of the reader's own team; All is everybody.
type CasualScope struct {
	Pay         bool
	All         bool
	Departments []string
}

// FullCasualScope is the scope for the service's own work, and for tests.
func FullCasualScope() CasualScope { return CasualScope{Pay: true, All: true} }

// casualLimitSQL is the last day a casual worker may be recorded: the day
// before six months are up, or the end of an extension HR gave with a reason.
const casualLimitSQL = `COALESCE(c.extended_until, ((c.started_on + INTERVAL '6 months')::date - 1))`

// casualSelect takes $1 pay, $2 all, $3 departments.
const casualSelect = `SELECT c.id, c.worker_no, c.name, c.job, COALESCE(d.code, '') AS department_code,
	COALESCE(d.name, '') AS department, c.site, c.started_on, c.ended_on, c.end_reason,
	CASE WHEN $1 THEN c.daily_rate END AS daily_rate, CASE WHEN $1 THEN c.piece_rate END AS piece_rate,
	c.unit, c.phone, c.mobile_money, c.nssf_no, c.status, COALESCE(e.employee_no, '') AS employee_no,
	(c.started_on + INTERVAL '6 months')::date AS limit_on, c.extended_until, c.extension_reason,
	COALESCE(TRIM(xb.first_name || ' ' || xb.last_name), '') AS extended_by,
	` + casualLimitSQL + ` AS works_until,
	(SELECT COUNT(*) FROM erp_casual_days x WHERE x.casual_id = c.id AND x.approved_at IS NULL)::int AS days_waiting,
	CASE WHEN $1 THEN (SELECT COALESCE(SUM(x.amount), 0) FROM erp_casual_days x WHERE x.casual_id = c.id AND x.approved_at IS NOT NULL AND x.voucher_id IS NULL) END AS owed
	FROM erp_casual_workers c LEFT JOIN erp_departments d ON d.id = c.department_id LEFT JOIN erp_employees e ON e.id = c.employee_id
	LEFT JOIN erp_employees xb ON xb.employee_no = NULLIF(c.extended_by_employee_no, '')
	WHERE ($2 OR d.code = ANY($3))`

func (sc CasualScope) args() []any {
	depts := sc.Departments
	if depts == nil {
		depts = []string{}
	}
	return []any{sc.Pay, sc.All, depts}
}

func (s *Store) ListCasuals(ctx context.Context, sc CasualScope) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, casualSelect+` ORDER BY c.status = 'working' DESC, c.name`, sc.args()...)
}

// casualInScope refuses a worker outside the reader's departments as not found.
func casualInScope(ctx context.Context, q querier, id uuid.UUID, sc CasualScope) error {
	var ok bool
	err := q.QueryRow(ctx, `SELECT $2 OR COALESCE(d.code = ANY($3), false) FROM erp_casual_workers c
		LEFT JOIN erp_departments d ON d.id = c.department_id WHERE c.id = $1`, id, sc.All, sc.args()[2]).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !ok) {
		return ErrNotFound
	}
	return err
}

type CasualInput struct {
	Name           string  `json:"name"`
	Job            string  `json:"job"`
	DepartmentCode string  `json:"department_code"`
	Site           string  `json:"site"`
	StartedOn      string  `json:"started_on"`
	DailyRate      float64 `json:"daily_rate"`
	PieceRate      float64 `json:"piece_rate"`
	Unit           string  `json:"unit"`
	Phone          string  `json:"phone"`
	MobileMoney    string  `json:"mobile_money"`
	NSSFNo         string  `json:"nssf_no"`
	// Rehire confirms taking back somebody who worked here before.
	Rehire bool `json:"rehire"`
}

// SaveCasual adds a worker, or changes one when id is given.
//
// Without pay the rates already held are kept on a change: somebody who may not
// see a rate does not overwrite it either.
func (s *Store) SaveCasual(ctx context.Context, id *uuid.UUID, in CasualInput, sc CasualScope) (json.RawMessage, error) {
	for _, f := range []*string{&in.Name, &in.Job, &in.Site, &in.Unit, &in.Phone, &in.MobileMoney, &in.NSSFNo} {
		*f = strings.TrimSpace(*f)
	}
	start, err := parseDay(in.StartedOn)
	if err != nil || in.Name == "" || in.Job == "" || in.DailyRate < 0 || in.PieceRate < 0 {
		return nil, ErrBadInput
	}
	if id != nil && !sc.Pay {
		if err := s.pool.QueryRow(ctx, `SELECT daily_rate, piece_rate FROM erp_casual_workers WHERE id = $1`, id).Scan(&in.DailyRate, &in.PieceRate); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrNotFound
			}
			return nil, err
		}
	}
	if in.DailyRate == 0 && in.PieceRate == 0 {
		return nil, refuse("enter a daily rate or a piece rate")
	}
	var saved uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var dept *uuid.UUID
		if in.DepartmentCode != "" {
			if err := tx.QueryRow(ctx, `SELECT id FROM erp_departments WHERE code = UPPER($1)`, in.DepartmentCode).Scan(&dept); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrBadInput
				}
				return err
			}
		}
		if id != nil {
			err := tx.QueryRow(ctx, `UPDATE erp_casual_workers SET name = $2, job = $3, department_id = $4, site = $5, started_on = $6,
				daily_rate = $7, piece_rate = $8, unit = $9, phone = $10, mobile_money = $11, nssf_no = $12, updated_at = NOW()
				WHERE id = $1 AND status = 'working' RETURNING id`, id, in.Name, in.Job, dept, in.Site, start, in.DailyRate,
				in.PieceRate, in.Unit, in.Phone, in.MobileMoney, in.NSSFNo).Scan(&saved)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if !in.Rehire {
			// Laying somebody off and taking them back can count as continuous work,
			// which is what the six-month limit is about.
			var before string
			err := tx.QueryRow(ctx, `SELECT worker_no FROM erp_casual_workers WHERE lower(name) = lower($1) LIMIT 1`, in.Name).Scan(&before)
			if err == nil {
				return refuse("%s worked here before as %s; going off and coming back can count as continuous work", in.Name, before)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		ref, err := nextRef(ctx, tx, "CW")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO erp_casual_workers (worker_no, name, job, department_id, site, started_on, daily_rate,
			piece_rate, unit, phone, mobile_money, nssf_no) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id`,
			ref, in.Name, in.Job, dept, in.Site, start, in.DailyRate, in.PieceRate, in.Unit, in.Phone, in.MobileMoney, in.NSSFNo).Scan(&saved)
	})
	if err != nil {
		return nil, err
	}
	return jsonRow(ctx, s.pool, casualSelect+` AND c.id = $4`, append(sc.args(), saved)...)
}

func (s *Store) EndCasual(ctx context.Context, id uuid.UUID, lastDay, reason string) error {
	day, err := parseDay(lastDay)
	if err != nil || strings.TrimSpace(reason) == "" {
		return ErrBadInput
	}
	tag, err := s.pool.Exec(ctx, `UPDATE erp_casual_workers SET status = 'ended', ended_on = $2, end_reason = $3, updated_at = NOW()
		WHERE id = $1 AND status = 'working' AND started_on <= $2`, id, day, strings.TrimSpace(reason))
	if err == nil && tag.RowsAffected() == 0 {
		return refuse("the last day is before they started, or they have already left")
	}
	return err
}

// ConvertCasual links a worker to the staff record made for them.
func (s *Store) ConvertCasual(ctx context.Context, id uuid.UUID, employeeNo string) error {
	p, err := findStaffer(ctx, s.pool, employeeNo)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE erp_casual_workers SET status = 'converted', employee_id = $2,
		ended_on = COALESCE($3::date, $4::date), updated_at = NOW() WHERE id = $1 AND status = 'working'`, id, p.id, p.hiredOn, todayHR())
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// CasualSheet is one day: everybody engaged on it, and what they did.
// past_limit marks somebody who may not be recorded on the day: six months
// are up and HR has not extended them.
func (s *Store) CasualSheet(ctx context.Context, date string, sc CasualScope) (json.RawMessage, error) {
	day, err := parseDay(date)
	if err != nil {
		return nil, err
	}
	return jsonRows(ctx, s.pool, `
		SELECT c.id, c.worker_no, c.name, c.job, c.site,
		       CASE WHEN $2 THEN c.daily_rate END AS daily_rate, CASE WHEN $2 THEN c.piece_rate END AS piece_rate, c.unit,
		       x.casual_id IS NOT NULL AS worked, COALESCE(x.units, 0) AS units, CASE WHEN $2 THEN COALESCE(x.amount, 0) END AS amount,
		       x.approved_at IS NOT NULL AS approved, x.voucher_id IS NOT NULL AS paid,
		       $1 > `+casualLimitSQL+` AS past_limit, `+casualLimitSQL+` AS works_until
		FROM erp_casual_workers c LEFT JOIN erp_casual_days x ON x.casual_id = c.id AND x.work_date = $1
		LEFT JOIN erp_departments d ON d.id = c.department_id
		WHERE c.started_on <= $1 AND (c.ended_on IS NULL OR c.ended_on >= $1) AND ($3 OR d.code = ANY($4))
		ORDER BY c.name`, day, sc.Pay, sc.All, sc.args()[2])
}

type CasualDayInput struct {
	CasualID uuid.UUID `json:"casual_id"`
	Worked   bool      `json:"worked"`
	Units    float64   `json:"units"`
}

func (s *Store) SaveCasualSheet(ctx context.Context, date string, rows []CasualDayInput, actor string, sc CasualScope) error {
	day, err := parseDay(date)
	if err != nil || len(rows) == 0 || len(rows) > 1000 {
		return ErrBadInput
	}
	if day.After(todayHR()) {
		return refuse("that day has not come yet")
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		for _, r := range rows {
			if r.Units < 0 {
				return ErrBadInput
			}
			if err := casualInScope(ctx, tx, r.CasualID, sc); err != nil {
				return err
			}
			if r.Worked {
				var name string
				var until time.Time
				if err := tx.QueryRow(ctx, `SELECT c.name, `+casualLimitSQL+` FROM erp_casual_workers c WHERE c.id = $1`, r.CasualID).Scan(&name, &until); err != nil {
					return err
				}
				if day.After(until) {
					return refuse("%s can be recorded up to %s: six months are up. Extend the engagement with a reason, or move them to a contract", name, dayText(until))
				}
			}
			// Approved days are closed: an approval is of the figures it was given on.
			if _, err := tx.Exec(ctx, `DELETE FROM erp_casual_days WHERE casual_id = $1 AND work_date = $2 AND approved_at IS NULL`, r.CasualID, day); err != nil {
				return err
			}
			if !r.Worked {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO erp_casual_days (casual_id, work_date, units, amount, recorded_by_employee_no)
				SELECT id, $2, $3, ROUND(daily_rate + piece_rate * $3), $4 FROM erp_casual_workers
				WHERE id = $1 AND started_on <= $2 AND (ended_on IS NULL OR ended_on >= $2)
				ON CONFLICT DO NOTHING`, r.CasualID, day, r.Units, actor); err != nil {
				return err
			}
		}
		return nil
	})
}

// ApproveCasualDay approves what was recorded for a day by somebody else.
func (s *Store) ApproveCasualDay(ctx context.Context, date, actor string, sc CasualScope) error {
	day, err := parseDay(date)
	if err != nil {
		return err
	}
	if actor == "" {
		return ErrForbidden
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE erp_casual_days x SET approved_at = NOW(), approved_by_employee_no = $2
			FROM erp_casual_workers c LEFT JOIN erp_departments d ON d.id = c.department_id
			WHERE c.id = x.casual_id AND x.work_date = $1 AND x.approved_at IS NULL AND x.recorded_by_employee_no <> $2
			  AND ($3 OR d.code = ANY($4))`, day, actor, sc.All, sc.args()[2])
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("there is nothing to approve: somebody other than who recorded the day has to approve it")
		}
		// Approved wages go to Finance to pay, in the same step.
		if s.StaffPaymentsInFinance() {
			return handOverCasualDays(ctx, tx, &day)
		}
		return nil
	})
}

func (s *Store) ReopenCasualDay(ctx context.Context, id uuid.UUID, date string) error {
	day, err := parseDay(date)
	if err != nil {
		return err
	}
	// A day handed to Finance is Finance's to pay: it is no longer reopened here.
	tag, err := s.pool.Exec(ctx, `UPDATE erp_casual_days x SET approved_at = NULL, approved_by_employee_no = ''
		WHERE x.casual_id = $1 AND x.work_date = $2 AND x.voucher_id IS NULL AND x.finance_payment_no = ''
		  AND NOT EXISTS (SELECT 1 FROM erp_finance_payables p WHERE p.casual_id = x.casual_id AND p.work_date = x.work_date)`, id, day)
	if err == nil && tag.RowsAffected() == 0 {
		return refuse("that day has been paid, or has gone to Finance to pay")
	}
	return err
}

// CasualWages is what each worker has earned on approved days not paid yet, up
// to a day. It is gross: tax is worked out in payroll, not here.
func (s *Store) CasualWages(ctx context.Context, upTo string, sc CasualScope) (json.RawMessage, error) {
	day, err := parseDay(upTo)
	if err != nil {
		return nil, err
	}
	return jsonRows(ctx, s.pool, `
		SELECT c.id, c.worker_no, c.name, c.job, c.site, COUNT(*)::int AS days, SUM(x.units) AS units, c.unit,
		       CASE WHEN $2 THEN SUM(x.amount) END AS amount, MIN(x.work_date) AS first_day, MAX(x.work_date) AS last_day
		FROM erp_casual_days x JOIN erp_casual_workers c ON c.id = x.casual_id LEFT JOIN erp_departments d ON d.id = c.department_id
		WHERE x.approved_at IS NOT NULL AND x.voucher_id IS NULL AND x.finance_payment_no = '' AND x.work_date <= $1 AND ($3 OR d.code = ANY($4))
		GROUP BY c.id ORDER BY c.name`, day, sc.Pay, sc.All, sc.args()[2])
}

func (s *Store) PayCasualWages(ctx context.Context, upTo, method string, d Desk) (json.RawMessage, error) {
	day, err := parseDay(upTo)
	if err != nil || !slices.Contains(payMethods, method) {
		return nil, ErrBadInput
	}
	if !d.Finance || d.EmployeeNo == "" {
		return nil, ErrForbidden
	}
	if s.StaffPaymentsInFinance() {
		return nil, errPaidInFinance()
	}
	var voucher uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if voucher, err = newVoucher(ctx, tx, method, d.EmployeeNo); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE erp_casual_days SET voucher_id = $1
			WHERE approved_at IS NOT NULL AND voucher_id IS NULL AND work_date <= $2`, voucher, day)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("no approved days are waiting to be paid")
		}
		_, err = tx.Exec(ctx, `UPDATE erp_payment_vouchers SET total = (SELECT SUM(amount) FROM erp_casual_days WHERE voucher_id = $1) WHERE id = $1`, voucher)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetVoucher(ctx, voucher, d.Pay)
}

// CasualDaysBetween feeds the casual labour report.
func (s *Store) CasualDaysBetween(ctx context.Context, from, to string, sc CasualScope) (json.RawMessage, error) {
	a, err := parseDay(from)
	if err != nil {
		return nil, err
	}
	b, err := parseDay(to)
	if err != nil {
		return nil, err
	}
	return jsonRows(ctx, s.pool, `SELECT c.worker_no, c.name, c.job, c.site, COALESCE(d.name, '') AS department,
		COUNT(*)::int AS days, SUM(x.units) AS units, CASE WHEN $3 THEN SUM(x.amount) END AS amount,
		CASE WHEN $3 THEN SUM(x.amount) FILTER (WHERE x.voucher_id IS NOT NULL) END AS paid
		FROM erp_casual_days x JOIN erp_casual_workers c ON c.id = x.casual_id LEFT JOIN erp_departments d ON d.id = c.department_id
		WHERE x.work_date BETWEEN $1 AND $2 AND x.approved_at IS NOT NULL AND ($4 OR d.code = ANY($5))
		GROUP BY c.id, d.name ORDER BY c.name`, a, b, sc.Pay, sc.All, sc.args()[2])
}

// ExtendCasual lets HR record somebody past six months, to a set day and with
// a reason, for at most another six months. Beyond that they need a contract.
func (s *Store) ExtendCasual(ctx context.Context, id uuid.UUID, until, reason, actor string) (json.RawMessage, error) {
	day, err := parseDay(until)
	if err != nil {
		return nil, err
	}
	reason = strings.Join(strings.Fields(reason), " ")
	if actor == "" {
		return nil, ErrForbidden
	}
	if reason == "" || len(reason) > 500 {
		return nil, refuse("say why they stay on past six months")
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var status string
		var limit time.Time
		err := tx.QueryRow(ctx, `SELECT status, (started_on + INTERVAL '6 months')::date FROM erp_casual_workers WHERE id = $1 FOR UPDATE`, id).Scan(&status, &limit)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != "working" {
			return refuse("only somebody still working can be extended")
		}
		if day.Before(limit) || day.Before(todayHR()) {
			return refuse("an extension runs past %s, and past today", dayText(limit.AddDate(0, 0, -1)))
		}
		if day.After(limit.AddDate(0, 6, -1)) {
			return refuse("an extension can run to %s at most; past that, move them to a contract", dayText(limit.AddDate(0, 6, -1)))
		}
		_, err = tx.Exec(ctx, `UPDATE erp_casual_workers SET extended_until = $2, extension_reason = $3, extended_by_employee_no = $4,
			updated_at = NOW() WHERE id = $1`, id, day, reason, actor)
		return err
	})
	if err != nil {
		return nil, err
	}
	return jsonRow(ctx, s.pool, casualSelect+` AND c.id = $4`, true, true, []string{}, id)
}
