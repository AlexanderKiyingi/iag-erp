package store

import (
	"context"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Leave carry-over (migration 033): what a person brings into a year from the
// year before. One calculation serves the request check (GetLeaveBalance), the
// balance published to Finance (RecomputeLeaveBalanceTx), the figure on each
// employee record, and the Leave page's list.
//
//   - The rule is the leave policy that fits the person best: one named on
//     their record, else the most specific by department and employment type.
//     None that allows it, nothing carries (the old leave-type cap is kept as
//     a fallback, and is 0 everywhere).
//   - Last year's unused days are worked out from the leave actually taken, not
//     read from a stored balance that only exists if a request was decided.
//   - A cap limits what carries; after the policy's months, carried days not
//     taken by then lapse. Carried days are used first.
//   - HR may set one person's figure for a year, with a reason. It replaces the
//     policy's figure; expiry still applies.

// LeaveCarry is what one person carried into one year.
type LeaveCarry struct {
	EmployeeNo string `json:"employee_no"`
	Name       string `json:"name"`
	Department string `json:"department"`
	LeaveType  string `json:"leave_type"`
	Year       int    `json:"year"`
	// Days carried in: the policy's figure after its cap, or HR's.
	Days float64 `json:"days"`
	// Usable is what still counts on the day asked about: Days, less what
	// lapsed untaken.
	Usable float64 `json:"usable"`
	// Lapsed is what was carried and not taken before it expired.
	Lapsed    float64 `json:"lapsed"`
	ExpiresOn *string `json:"expires_on"`
	// Source is "policy", "adjusted" (HR's figure) or "none".
	Source string `json:"source"`
	Policy string `json:"policy"`
	Reason string `json:"reason"`
	SetBy  string `json:"set_by"`
}

type carryRule struct {
	policy string
	carry  string // none, capped, uncapped
	cap    float64
	expiry int
}

type carryPolicy struct {
	id                                          uuid.UUID
	name, leaveType, employmentType, department string
	rule                                        carryRule
}

type carryPerson struct {
	id                                              uuid.UUID
	no, name, deptCode, deptName, employment, named string
	hire                                            *time.Time
}

type carryRequest struct {
	starts time.Time
	days   float64
}

type carryAdjustment struct {
	days       float64
	reason, by string
}

type carryBook struct {
	typeID       uuid.UUID
	typeCode     string
	typeName     string
	daysPerYear  float64
	paid         bool
	accruesAfter int
	legacyCap    float64
	policies     []carryPolicy
	people       []carryPerson
	requests     map[uuid.UUID][]carryRequest
	adjustments  map[uuid.UUID]map[int]carryAdjustment
}

// carryDepth is how many years back a carried balance is followed: carried
// days that themselves came from the year before.
const carryDepth = 2

func normLeaveType(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.TrimSpace(strings.TrimSuffix(s, " leave"))
}

// loadCarryBook reads what the calculation needs for one leave type: the
// people (nil ids is everyone still working), their approved requests from
// carryDepth years before year, policies and HR's figures.
func loadCarryBook(ctx context.Context, q querier, leaveTypeID *uuid.UUID, typeCode string, ids []uuid.UUID, year int) (*carryBook, error) {
	b := &carryBook{requests: map[uuid.UUID][]carryRequest{}, adjustments: map[uuid.UUID]map[int]carryAdjustment{}}
	err := q.QueryRow(ctx, `
		SELECT id, code, name, days_per_year, paid, accrues_after_months, carry_over_max_days
		FROM erp_leave_types WHERE ($1::uuid IS NOT NULL AND id = $1) OR ($1::uuid IS NULL AND code = $2)`,
		leaveTypeID, strings.ToUpper(typeCode)).
		Scan(&b.typeID, &b.typeCode, &b.typeName, &b.daysPerYear, &b.paid, &b.accruesAfter, &b.legacyCap)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	rows, err := q.Query(ctx, `
		SELECT id, name, leave_type, employment_type, department, carry_forward, carry_forward_cap, carry_forward_expiry_months
		FROM erp_leave_policies WHERE status = 'active' ORDER BY created_at, name`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p carryPolicy
		if err := rows.Scan(&p.id, &p.name, &p.leaveType, &p.employmentType, &p.department,
			&p.rule.carry, &p.rule.cap, &p.rule.expiry); err != nil {
			rows.Close()
			return nil, err
		}
		p.rule.policy = p.name
		b.policies = append(b.policies, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var idFilter any
	if ids != nil {
		idFilter = ids
	}
	rows, err = q.Query(ctx, `
		SELECT e.id, e.employee_no, trim(e.first_name || ' ' || e.last_name), COALESCE(d.code, ''), COALESCE(d.name, ''),
		       e.employment_type, COALESCE(e.attrs->>'leavePolicy', ''), e.hire_date
		FROM erp_employees e LEFT JOIN erp_departments d ON d.id = e.department_id
		WHERE ($1::uuid[] IS NULL AND e.status IN ('active', 'on_leave', 'probation', 'suspended'))
		   OR e.id = ANY($1::uuid[])
		ORDER BY e.last_name, e.first_name`, idFilter)
	if err != nil {
		return nil, err
	}
	var all []uuid.UUID
	for rows.Next() {
		var who carryPerson
		if err := rows.Scan(&who.id, &who.no, &who.name, &who.deptCode, &who.deptName, &who.employment, &who.named, &who.hire); err != nil {
			rows.Close()
			return nil, err
		}
		b.people = append(b.people, who)
		all = append(all, who.id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return b, nil
	}

	rows, err = q.Query(ctx, `
		SELECT employee_id, starts_on, days FROM erp_leave_requests
		WHERE leave_type_id = $1 AND status = 'approved' AND employee_id = ANY($2)
		  AND EXTRACT(YEAR FROM starts_on) BETWEEN $3 AND $4`, b.typeID, all, year-carryDepth-1, year)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		var r carryRequest
		if err := rows.Scan(&id, &r.starts, &r.days); err != nil {
			rows.Close()
			return nil, err
		}
		b.requests[id] = append(b.requests[id], r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = q.Query(ctx, `
		SELECT employee_id, accrual_year, days, reason, set_by_employee_no FROM erp_leave_carry_adjustments
		WHERE leave_type_id = $1 AND employee_id = ANY($2) AND accrual_year BETWEEN $3 AND $4`,
		b.typeID, all, year-carryDepth, year)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		var y int
		var a carryAdjustment
		if err := rows.Scan(&id, &y, &a.days, &a.reason, &a.by); err != nil {
			rows.Close()
			return nil, err
		}
		if b.adjustments[id] == nil {
			b.adjustments[id] = map[int]carryAdjustment{}
		}
		b.adjustments[id][y] = a
	}
	rows.Close()
	return b, rows.Err()
}

// rule is the carry-forward rule for one person on this leave type.
func (b *carryBook) rule(p carryPerson) carryRule {
	norm := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	want := normLeaveType(b.typeName)
	code := normLeaveType(b.typeCode)
	var fits []carryPolicy
	for _, pol := range b.policies {
		t := normLeaveType(pol.leaveType)
		if t == "" || t == want || t == code {
			fits = append(fits, pol)
		}
	}
	if named := norm(p.named); named != "" {
		for _, pol := range fits {
			if norm(pol.name) == named || pol.id.String() == named {
				return pol.rule
			}
		}
	}
	best, bestScore := -1, -1
	for i, pol := range fits {
		score := 0
		if d := norm(pol.department); d != "" {
			if d != norm(p.deptCode) && d != norm(p.deptName) {
				continue
			}
			score += 2
		}
		if e := norm(pol.employmentType); e != "" {
			if e != norm(p.employment) {
				continue
			}
			score++
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	if best >= 0 {
		return fits[best].rule
	}
	if b.legacyCap > 0 {
		return carryRule{carry: "capped", cap: b.legacyCap}
	}
	return carryRule{carry: "none"}
}

func (b *carryBook) taken(id uuid.UUID, from, to time.Time) float64 {
	var sum float64
	for _, r := range b.requests[id] {
		if !r.starts.Before(from) && !r.starts.After(to) {
			sum += r.days
		}
	}
	return sum
}

func yearStart(year int) time.Time { return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC) }
func yearEnd(year int) time.Time   { return time.Date(year, 12, 31, 0, 0, 0, 0, time.UTC) }

// expiresOn is the last day carried days may be used: the end of the policy's
// last month. Nil when they never lapse.
func expiresOn(year, months int) *time.Time {
	if months <= 0 {
		return nil
	}
	d := yearStart(year).AddDate(0, months, -1)
	return &d
}

// carried works out what p brought into year, and what of it still counts on asOf.
func (b *carryBook) carried(p carryPerson, year int, asOf time.Time, depth int) LeaveCarry {
	out := LeaveCarry{EmployeeNo: p.no, Name: p.name, Department: firstNonEmpty(p.deptName, p.deptCode),
		LeaveType: b.typeName, Year: year, Source: "none"}
	if !b.paid {
		return out
	}
	rule := b.rule(p)
	out.Policy = rule.policy
	if exp := expiresOn(year, rule.expiry); exp != nil {
		v := exp.Format(dayLayout)
		out.ExpiresOn = &v
	}
	if adj, ok := b.adjustments[p.id][year]; ok {
		out.Days, out.Source, out.Reason, out.SetBy = adj.days, "adjusted", adj.reason, adj.by
	} else if rule.carry != "none" && p.hire != nil && p.hire.Year() < year {
		prior := yearEnd(year - 1)
		var opening float64
		if depth > 0 {
			opening = b.carried(p, year-1, prior, depth-1).Usable
		}
		earned := earnedToDate(b.daysPerYear, p.hire.UTC(), b.accruesAfter, prior)
		unused := math.Max(0, opening+earned-b.taken(p.id, yearStart(year-1), prior))
		if rule.carry == "capped" && rule.cap > 0 {
			unused = math.Min(unused, rule.cap)
		}
		out.Days, out.Source = round2(unused), "policy"
	}
	out.Usable = out.Days
	if exp := expiresOn(year, rule.expiry); exp != nil && asOf.After(*exp) {
		// Carried days are used first: what was taken by the expiry is what
		// of them was used; the rest lapsed.
		usedBy := b.taken(p.id, yearStart(year), *exp)
		out.Usable = round2(math.Min(out.Days, usedBy))
		out.Lapsed = round2(out.Days - out.Usable)
	}
	return out
}

func (b *carryBook) person(id uuid.UUID) (carryPerson, bool) {
	for _, p := range b.people {
		if p.id == id {
			return p, true
		}
	}
	return carryPerson{}, false
}

// leaveCarryFor is one person's carry into year on one leave type, as of asOf.
func leaveCarryFor(ctx context.Context, q querier, employeeID, leaveTypeID uuid.UUID, year int, asOf time.Time) (LeaveCarry, error) {
	b, err := loadCarryBook(ctx, q, &leaveTypeID, "", []uuid.UUID{employeeID}, year)
	if err != nil {
		return LeaveCarry{}, err
	}
	p, ok := b.person(employeeID)
	if !ok {
		return LeaveCarry{}, ErrNotFound
	}
	return b.carried(p, year, asOf, carryDepth), nil
}

// ListLeaveCarry is annual leave carried into year by everyone still working
// (restrict, when not nil, limits it to those employee numbers), as of today
// for this year and the year's end for another.
func (s *Store) ListLeaveCarry(ctx context.Context, year int, restrict []string) ([]LeaveCarry, error) {
	now := time.Now().UTC()
	if year <= 0 {
		year = now.Year()
	}
	asOf := now
	if year != now.Year() {
		asOf = yearEnd(year)
	}
	b, err := loadCarryBook(ctx, s.pool, nil, "ANNUAL", nil, year)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, no := range restrict {
		allowed[no] = true
	}
	out := []LeaveCarry{}
	for _, p := range b.people {
		if restrict != nil && !allowed[p.no] {
			continue
		}
		out = append(out, b.carried(p, year, asOf, carryDepth))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Days > out[j].Days })
	return out, nil
}

// AnnualCarry is this year's annual-leave carry for the given people, keyed by
// employee number, for the employee records.
func (s *Store) AnnualCarry(ctx context.Context, ids []uuid.UUID) (map[string]LeaveCarry, error) {
	out := map[string]LeaveCarry{}
	if len(ids) == 0 {
		return out, nil
	}
	now := time.Now().UTC()
	b, err := loadCarryBook(ctx, s.pool, nil, "ANNUAL", ids, now.Year())
	if errors.Is(err, ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, p := range b.people {
		out[p.no] = b.carried(p, now.Year(), now, carryDepth)
	}
	return out, nil
}

// SetLeaveCarry records HR's figure for what one person carried into year.
func (s *Store) SetLeaveCarry(ctx context.Context, employeeNo string, year int, days float64, reason, actor string) (LeaveCarry, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return LeaveCarry{}, refuse("Say why the carried days are being set by hand")
	}
	if days < 0 || days > 366 {
		return LeaveCarry{}, refuse("Carried days are from 0 to 366")
	}
	now := time.Now().UTC().Year()
	if year < now-1 || year > now+1 {
		return LeaveCarry{}, refuse("Carried days can be set for last year, this year or next")
	}
	var empID, typeID uuid.UUID
	err := s.pool.QueryRow(ctx, `SELECT e.id, t.id FROM erp_employees e, erp_leave_types t WHERE e.employee_no = $1 AND t.code = 'ANNUAL'`,
		employeeNo).Scan(&empID, &typeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return LeaveCarry{}, ErrNotFound
	}
	if err != nil {
		return LeaveCarry{}, err
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO erp_leave_carry_adjustments (employee_id, leave_type_id, accrual_year, days, reason, set_by_employee_no)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (employee_id, leave_type_id, accrual_year) DO UPDATE
			SET days = EXCLUDED.days, reason = EXCLUDED.reason, set_by_employee_no = EXCLUDED.set_by_employee_no, updated_at = NOW()`,
			empID, typeID, year, round2(days), reason, actor); err != nil {
			return err
		}
		return s.refreshBalanceTx(ctx, tx, empID, typeID, year)
	})
	if err != nil {
		return LeaveCarry{}, err
	}
	return leaveCarryFor(ctx, s.pool, empID, typeID, year, carryAsOf(year))
}

// ClearLeaveCarry drops HR's figure: the policy decides again.
func (s *Store) ClearLeaveCarry(ctx context.Context, employeeNo string, year int) (LeaveCarry, error) {
	var empID, typeID uuid.UUID
	err := s.pool.QueryRow(ctx, `SELECT e.id, t.id FROM erp_employees e, erp_leave_types t WHERE e.employee_no = $1 AND t.code = 'ANNUAL'`,
		employeeNo).Scan(&empID, &typeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return LeaveCarry{}, ErrNotFound
	}
	if err != nil {
		return LeaveCarry{}, err
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM erp_leave_carry_adjustments WHERE employee_id = $1 AND leave_type_id = $2 AND accrual_year = $3`,
			empID, typeID, year); err != nil {
			return err
		}
		return s.refreshBalanceTx(ctx, tx, empID, typeID, year)
	})
	if err != nil {
		return LeaveCarry{}, err
	}
	return leaveCarryFor(ctx, s.pool, empID, typeID, year, carryAsOf(year))
}

func carryAsOf(year int) time.Time {
	now := time.Now().UTC()
	if year == now.Year() {
		return now
	}
	return yearEnd(year)
}

// refreshBalanceTx rewrites the stored balance for this year (the one Finance
// is told about) when a change to carried days touches it.
func (s *Store) refreshBalanceTx(ctx context.Context, tx pgx.Tx, employeeID, leaveTypeID uuid.UUID, year int) error {
	if year != time.Now().UTC().Year() {
		return nil
	}
	bal, err := s.RecomputeLeaveBalanceTx(ctx, tx, employeeID, leaveTypeID, time.Now().UTC())
	if err != nil {
		return err
	}
	return s.PublishLeaveBalanceTx(ctx, tx, bal)
}

// RefreshCarriedBalances keeps the stored annual balances (and Finance) in
// step with carry-over as days pass: a new year brings carried days in, and
// an expiry date takes the untaken ones away. Only balances whose carried
// days differ are rewritten. It answers how many.
func (s *Store) RefreshCarriedBalances(ctx context.Context) (int, error) {
	now := time.Now().UTC()
	b, err := loadCarryBook(ctx, s.pool, nil, "ANNUAL", nil, now.Year())
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil || !b.paid {
		return 0, err
	}
	stored := map[uuid.UUID]float64{}
	rows, err := s.pool.Query(ctx, `SELECT employee_id, opening_days FROM erp_leave_balances WHERE leave_type_id = $1 AND accrual_year = $2`,
		b.typeID, now.Year())
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id uuid.UUID
		var opening float64
		if err := rows.Scan(&id, &opening); err != nil {
			rows.Close()
			return 0, err
		}
		stored[id] = opening
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, p := range b.people {
		want := b.carried(p, now.Year(), now, carryDepth).Usable
		have, ok := stored[p.id]
		if (ok && math.Abs(have-want) < 0.005) || (!ok && want == 0) {
			continue
		}
		if err := s.inTx(ctx, func(tx pgx.Tx) error { return s.refreshBalanceTx(ctx, tx, p.id, b.typeID, now.Year()) }); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
