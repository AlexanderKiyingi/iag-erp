package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Casual workers: paid by the day or by the piece, approved day by day, and for
// no longer than six months before they need a contract.

const casualSelect = `SELECT c.id, c.worker_no, c.name, c.job, COALESCE(d.code, '') AS department_code,
	COALESCE(d.name, '') AS department, c.site, c.started_on, c.ended_on, c.end_reason, c.daily_rate, c.piece_rate,
	c.unit, c.phone, c.mobile_money, c.nssf_no, c.status, COALESCE(e.employee_no, '') AS employee_no,
	(c.started_on + INTERVAL '6 months')::date AS limit_on,
	(SELECT COUNT(*) FROM erp_casual_days x WHERE x.casual_id = c.id AND x.approved_at IS NULL)::int AS days_waiting,
	(SELECT COALESCE(SUM(x.amount), 0) FROM erp_casual_days x WHERE x.casual_id = c.id AND x.approved_at IS NOT NULL AND x.voucher_id IS NULL) AS owed
	FROM erp_casual_workers c LEFT JOIN erp_departments d ON d.id = c.department_id LEFT JOIN erp_employees e ON e.id = c.employee_id`

func (s *Store) ListCasuals(ctx context.Context) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, casualSelect+` ORDER BY c.status = 'working' DESC, c.name`)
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
func (s *Store) SaveCasual(ctx context.Context, id *uuid.UUID, in CasualInput) (json.RawMessage, error) {
	for _, f := range []*string{&in.Name, &in.Job, &in.Site, &in.Unit, &in.Phone, &in.MobileMoney, &in.NSSFNo} {
		*f = strings.TrimSpace(*f)
	}
	start, err := parseDay(in.StartedOn)
	if err != nil || in.Name == "" || in.Job == "" || in.DailyRate < 0 || in.PieceRate < 0 {
		return nil, ErrBadInput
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
	return jsonRow(ctx, s.pool, casualSelect+` WHERE c.id = $1`, saved)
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
func (s *Store) CasualSheet(ctx context.Context, date string) (json.RawMessage, error) {
	day, err := parseDay(date)
	if err != nil {
		return nil, err
	}
	return jsonRows(ctx, s.pool, `
		SELECT c.id, c.worker_no, c.name, c.job, c.site, c.daily_rate, c.piece_rate, c.unit,
		       x.casual_id IS NOT NULL AS worked, COALESCE(x.units, 0) AS units, COALESCE(x.amount, 0) AS amount,
		       x.approved_at IS NOT NULL AS approved, x.voucher_id IS NOT NULL AS paid
		FROM erp_casual_workers c LEFT JOIN erp_casual_days x ON x.casual_id = c.id AND x.work_date = $1
		WHERE c.started_on <= $1 AND (c.ended_on IS NULL OR c.ended_on >= $1) ORDER BY c.name`, day)
}

type CasualDayInput struct {
	CasualID uuid.UUID `json:"casual_id"`
	Worked   bool      `json:"worked"`
	Units    float64   `json:"units"`
}

func (s *Store) SaveCasualSheet(ctx context.Context, date string, rows []CasualDayInput, actor string) error {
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
func (s *Store) ApproveCasualDay(ctx context.Context, date, actor string) error {
	day, err := parseDay(date)
	if err != nil {
		return err
	}
	if actor == "" {
		return ErrForbidden
	}
	tag, err := s.pool.Exec(ctx, `UPDATE erp_casual_days SET approved_at = NOW(), approved_by_employee_no = $2
		WHERE work_date = $1 AND approved_at IS NULL AND recorded_by_employee_no <> $2`, day, actor)
	if err == nil && tag.RowsAffected() == 0 {
		return refuse("there is nothing to approve: somebody other than who recorded the day has to approve it")
	}
	return err
}

func (s *Store) ReopenCasualDay(ctx context.Context, id uuid.UUID, date string) error {
	day, err := parseDay(date)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE erp_casual_days SET approved_at = NULL, approved_by_employee_no = ''
		WHERE casual_id = $1 AND work_date = $2 AND voucher_id IS NULL`, id, day)
	if err == nil && tag.RowsAffected() == 0 {
		return refuse("that day has been paid")
	}
	return err
}

// CasualWages is what each worker has earned on approved days not paid yet, up
// to a day. It is gross: tax is worked out in payroll, not here.
func (s *Store) CasualWages(ctx context.Context, upTo string) (json.RawMessage, error) {
	day, err := parseDay(upTo)
	if err != nil {
		return nil, err
	}
	return jsonRows(ctx, s.pool, `
		SELECT c.id, c.worker_no, c.name, c.job, c.site, COUNT(*)::int AS days, SUM(x.units) AS units, c.unit, SUM(x.amount) AS amount,
		       MIN(x.work_date) AS first_day, MAX(x.work_date) AS last_day
		FROM erp_casual_days x JOIN erp_casual_workers c ON c.id = x.casual_id
		WHERE x.approved_at IS NOT NULL AND x.voucher_id IS NULL AND x.work_date <= $1
		GROUP BY c.id ORDER BY c.name`, day)
}

func (s *Store) PayCasualWages(ctx context.Context, upTo, method string, d Desk) (json.RawMessage, error) {
	day, err := parseDay(upTo)
	if err != nil || !slices.Contains(payMethods, method) {
		return nil, ErrBadInput
	}
	if !d.Finance || d.EmployeeNo == "" {
		return nil, ErrForbidden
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
func (s *Store) CasualDaysBetween(ctx context.Context, from, to string) (json.RawMessage, error) {
	a, err := parseDay(from)
	if err != nil {
		return nil, err
	}
	b, err := parseDay(to)
	if err != nil {
		return nil, err
	}
	return jsonRows(ctx, s.pool, `SELECT c.worker_no, c.name, c.job, c.site, COALESCE(d.name, '') AS department,
		COUNT(*)::int AS days, SUM(x.units) AS units, SUM(x.amount) AS amount, SUM(x.amount) FILTER (WHERE x.voucher_id IS NOT NULL) AS paid
		FROM erp_casual_days x JOIN erp_casual_workers c ON c.id = x.casual_id LEFT JOIN erp_departments d ON d.id = c.department_id
		WHERE x.work_date BETWEEN $1 AND $2 AND x.approved_at IS NOT NULL GROUP BY c.id, d.name ORDER BY c.name`, a, b)
}
