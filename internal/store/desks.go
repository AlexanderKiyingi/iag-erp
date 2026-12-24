package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// What the HR desks (staff requests, roster, casual workers, safety, items)
// have in common.

// querier is a pool or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// jsonRows answers with the rows of a query as JSON objects named after its
// columns. Dates come out as "2026-12-20".
func jsonRows(ctx context.Context, q querier, sql string, args ...any) (json.RawMessage, error) {
	var out json.RawMessage
	err := q.QueryRow(ctx, `SELECT COALESCE(json_agg(t), '[]') FROM (`+sql+`) t`, args...).Scan(&out)
	return out, err
}

func jsonRow(ctx context.Context, q querier, sql string, args ...any) (json.RawMessage, error) {
	var out json.RawMessage
	err := q.QueryRow(ctx, `SELECT row_to_json(t) FROM (`+sql+`) t`, args...).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return out, err
}

// refuse is a rule saying no, in words the person who asked can act on.
func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrConflict}, args...)...)
}

// nextRef gives the next number of a series: TRV-0001, TRV-0002.
func nextRef(ctx context.Context, q querier, prefix string) (string, error) {
	var n int
	err := q.QueryRow(ctx, `INSERT INTO erp_reference_counters (prefix, last) VALUES ($1, 1)
		ON CONFLICT (prefix) DO UPDATE SET last = erp_reference_counters.last + 1 RETURNING last`, prefix).Scan(&n)
	return fmt.Sprintf("%s-%04d", prefix, n), err
}

func (s *Store) inTx(ctx context.Context, do func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const dayLayout = "2006-01-02"

func parseDay(raw string) (time.Time, error) {
	if len(raw) > 10 {
		raw = raw[:10]
	}
	day, err := time.Parse(dayLayout, strings.TrimSpace(raw))
	if err != nil {
		return day, ErrBadInput
	}
	return day, nil
}

// hrZone is where the working day is counted: Kampala is UTC+3, so a UTC date
// is yesterday's until three in the morning.
var hrZone = time.FixedZone("EAT", 3*60*60)

func todayHR() time.Time {
	y, m, d := time.Now().In(hrZone).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func dayText(t time.Time) string { return t.Format("2 Jan 2006") }

// staffer is the little the desks need to know about somebody.
type staffer struct {
	id, managerID        *uuid.UUID
	no, name, status     string
	managerNo            string
	managerOK, isManager bool
	hiredOn              *time.Time
	attrs                map[string]any
}

func findStaffer(ctx context.Context, q querier, employeeNo string) (*staffer, error) {
	var p staffer
	var attrs []byte
	err := q.QueryRow(ctx, `
		SELECT e.id, e.employee_no, TRIM(e.first_name || ' ' || e.last_name), e.status, e.manager_id,
		       COALESCE(m.employee_no, ''), COALESCE(m.status <> 'terminated', false),
		       EXISTS (SELECT 1 FROM erp_employees r WHERE r.manager_id = e.id AND r.status <> 'terminated'),
		       e.hire_date, e.attrs
		FROM erp_employees e LEFT JOIN erp_employees m ON m.id = e.manager_id
		WHERE e.employee_no = $1`, strings.TrimSpace(employeeNo)).
		Scan(&p.id, &p.no, &p.name, &p.status, &p.managerID, &p.managerNo, &p.managerOK, &p.isManager, &p.hiredOn, &attrs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	p.attrs = scanAttrs(attrs)
	return &p, err
}

// TeamOf is a manager's whole reporting tree, without the manager.
func (s *Store) TeamOf(ctx context.Context, employeeNo string) ([]string, error) {
	var out []string
	err := s.pool.QueryRow(ctx, `
		WITH RECURSIVE tree AS (
		    SELECT id, employee_no, 0 AS depth FROM erp_employees WHERE employee_no = $1
		  UNION
		    SELECT e.id, e.employee_no, t.depth + 1 FROM erp_employees e JOIN tree t ON e.manager_id = t.id
		    WHERE t.depth < 20
		)
		SELECT COALESCE(array_agg(DISTINCT employee_no) FILTER (WHERE employee_no <> $1), '{}') FROM tree`,
		employeeNo).Scan(&out)
	return out, err
}

// ---------------------------------------------------------------------------
// Notices: what the bell shows
// ---------------------------------------------------------------------------

func notice(ctx context.Context, q querier, employeeID *uuid.UUID, title, link string) error {
	if employeeID == nil {
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO erp_notices (employee_id, title, link) VALUES ($1, $2, $3)`, employeeID, title, link)
	return err
}

func (s *Store) ListNotices(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `
		SELECT n.id, n.title, n.link, n.created_at, n.read_at IS NOT NULL AS read
		FROM erp_notices n JOIN erp_employees e ON e.id = n.employee_id
		WHERE e.employee_no = $1 ORDER BY n.created_at DESC LIMIT 50`, employeeNo)
}

func (s *Store) ReadNotices(ctx context.Context, employeeNo string) error {
	_, err := s.pool.Exec(ctx, `UPDATE erp_notices n SET read_at = NOW() FROM erp_employees e
		WHERE e.id = n.employee_id AND e.employee_no = $1 AND n.read_at IS NULL`, employeeNo)
	return err
}

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

// AllowanceType is one thing staff can claim.
type AllowanceType struct {
	Name string `json:"name"`
	// Basis is "rate" (quantity times Rate), "actual" (the money spent) or
	// "overtime" (hours at the person's own hourly pay).
	Basis string  `json:"basis"`
	Unit  string  `json:"unit"`
	Rate  float64 `json:"rate"`
	Taxed bool    `json:"taxed"`
}

type ShiftType struct {
	Code   string  `json:"code"`
	Name   string  `json:"name"`
	Starts string  `json:"starts"`
	Ends   string  `json:"ends"`
	Hours  float64 `json:"hours"`
	// Night shifts earn the night allowance.
	Night bool `json:"night"`
}

// span is when the shift starts and ends, in minutes from midnight of its day.
func (t ShiftType) span() (int, int) {
	at := func(v string) int {
		var h, m int
		_, _ = fmt.Sscanf(v, "%d:%d", &h, &m)
		return h*60 + m
	}
	from, to := at(t.Starts), at(t.Ends)
	if to <= from {
		to += 24 * 60
	}
	return from, to
}

type PerDiemRate struct {
	Zone     string  `json:"zone"`
	Staff    float64 `json:"staff"`
	Managers float64 `json:"managers"`
}

type HRSettings struct {
	OvertimeMultiplier float64         `json:"overtime_multiplier"`
	RestDayMultiplier  float64         `json:"rest_day_multiplier"`
	NightAllowance     float64         `json:"night_allowance"`
	AccountDays        int             `json:"account_days"`
	DirectorAbove      float64         `json:"director_above"`
	FinanceLoanAbove   float64         `json:"finance_loan_above"`
	PerDiem            []PerDiemRate   `json:"per_diem"`
	Allowances         []AllowanceType `json:"allowances"`
	Shifts             []ShiftType     `json:"shifts"`
	// PayDay is "last" (the last working day), a day of the month "1" to "31",
	// or empty until HR sets it. A day off work moves back to the working day
	// before it.
	PayDay string `json:"pay_day"`
	// ProbationDays is how long a new starter is on probation; 0 until HR sets it.
	ProbationDays int `json:"probation_days"`
	// PayrollProRata is how unpaid leave reduces basic pay: "fixed_30" (the
	// IAG rule, decision 2026-12-22: basic ÷ 30 a day in every month),
	// "working_days" or "calendar_days". Changing it changes net pay, so Finance
	// confirms a change (see settingRates).
	PayrollProRata string `json:"payroll_pro_rata"`
}

// Rates start at zero, and a claim for something without a rate is refused
// until HR sets one. Limits start at zero too: until HR says what Finance or
// the director need not see, they see everything.
func defaultHRSettings() HRSettings {
	return HRSettings{
		PayrollProRata: ProRataFixed30, OvertimeMultiplier: 1.5, RestDayMultiplier: 2, AccountDays: 5,
		PerDiem: []PerDiemRate{{Zone: "Kampala and large towns"}, {Zone: "Other districts"}, {Zone: "East Africa"}, {Zone: "Rest of the world"}},
		Allowances: []AllowanceType{
			{Name: "Food allowance", Basis: "rate", Unit: "day", Taxed: true},
			{Name: "Overtime", Basis: "overtime", Unit: "hour", Taxed: true},
			{Name: "Transport refund", Basis: "actual"},
			{Name: "Mileage", Basis: "rate", Unit: "km"},
			{Name: "Airtime", Basis: "rate", Unit: "month", Taxed: true},
			{Name: "Standby", Basis: "rate", Unit: "night", Taxed: true},
			{Name: "Acting allowance", Basis: "rate", Unit: "week", Taxed: true},
			{Name: "Field allowance", Basis: "rate", Unit: "day", Taxed: true},
		},
		Shifts: []ShiftType{
			{Code: "D", Name: "Day", Starts: "08:00", Ends: "17:00", Hours: 8},
			{Code: "E", Name: "Early", Starts: "06:00", Ends: "14:00", Hours: 8},
			{Code: "L", Name: "Late", Starts: "14:00", Ends: "22:00", Hours: 8},
			{Code: "N", Name: "Night", Starts: "22:00", Ends: "06:00", Hours: 8, Night: true},
		},
	}
}

func (s *Store) HRSettings(ctx context.Context) (HRSettings, error) {
	out := defaultHRSettings()
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT data FROM erp_hr_settings`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	// Lists are replaced, not merged into the defaults element by element.
	saved := HRSettings{}
	if err := json.Unmarshal(raw, &saved); err != nil {
		return out, err
	}
	if len(saved.PerDiem) > 0 {
		out.PerDiem = nil
	}
	if len(saved.Allowances) > 0 {
		out.Allowances = nil
	}
	if len(saved.Shifts) > 0 {
		out.Shifts = nil
	}
	return out, json.Unmarshal(raw, &out)
}

func (in HRSettings) check() error {
	if in.OvertimeMultiplier < 1 || in.RestDayMultiplier < 1 || in.NightAllowance < 0 || in.AccountDays < 1 ||
		in.AccountDays > 60 || in.DirectorAbove < 0 || in.FinanceLoanAbove < 0 ||
		len(in.PerDiem) == 0 || len(in.Allowances) == 0 || len(in.Shifts) == 0 {
		return ErrBadInput
	}
	if !ValidProRata(in.PayrollProRata) {
		return ErrBadInput
	}
	if in.ProbationDays < 0 || in.ProbationDays > 365 {
		return ErrBadInput
	}
	if in.PayDay != "" && in.PayDay != "last" {
		if n, err := strconv.Atoi(in.PayDay); err != nil || n < 1 || n > 31 {
			return ErrBadInput
		}
	}
	seen := map[string]bool{}
	named := func(group, name string) bool {
		key := group + strings.ToLower(strings.TrimSpace(name))
		if strings.TrimSpace(name) == "" || seen[key] {
			return false
		}
		seen[key] = true
		return true
	}
	for _, p := range in.PerDiem {
		if !named("z", p.Zone) || p.Staff < 0 || p.Managers < 0 {
			return ErrBadInput
		}
	}
	for _, t := range in.Allowances {
		if !named("a", t.Name) || t.Rate < 0 || (t.Basis != "rate" && t.Basis != "actual" && t.Basis != "overtime") {
			return ErrBadInput
		}
	}
	for _, t := range in.Shifts {
		_, e1 := time.Parse("15:04", t.Starts)
		_, e2 := time.Parse("15:04", t.Ends)
		if !named("s", t.Code) || t.Name == "" || t.Hours <= 0 || t.Hours > 16 || e1 != nil || e2 != nil {
			return ErrBadInput
		}
	}
	return nil
}

func (s *Store) SaveHRSettings(ctx context.Context, in HRSettings) (HRSettings, error) {
	if err := in.check(); err != nil {
		return in, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return in, err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO erp_hr_settings (data) VALUES ($1)
		ON CONFLICT (only_row) DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`, raw)
	return in, err
}
