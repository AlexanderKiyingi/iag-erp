package store

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// The weekly roster: who works which shift on which day. Production owns the
// factory's shifts; this is people's hours, for cover, rest and the night
// allowance.

type RosterPerson struct {
	EmployeeNo string `json:"employee_no"`
	Name       string `json:"name"`
	JobTitle   string `json:"job_title"`
	Department string `json:"department"`
	// Days holds a shift code per date; a missing date is a day off.
	Days map[string]string `json:"days"`
	// Away holds "leave" or "suspended" per date.
	Away map[string]string `json:"away"`
}

type RosterWeek struct {
	WeekStart   string            `json:"week_start"`
	PublishedAt *time.Time        `json:"published_at"`
	Shifts      []ShiftType       `json:"shifts"`
	Holidays    map[string]string `json:"holidays"`
	People      []RosterPerson    `json:"people"`
	Warnings    []string          `json:"warnings"`
	// NightAllowance is paid for each night shift.
	NightAllowance float64 `json:"night_allowance"`
}

func mondayOf(day time.Time) time.Time { return day.AddDate(0, 0, -(int(day.Weekday())+6)%7) }

// Roster is one week for the people this desk may plan. A week nobody
// published is a draft, and only who plans it sees it as one.
func (s *Store) Roster(ctx context.Context, week string, d Desk) (*RosterWeek, error) {
	start := todayHR()
	if week != "" {
		var err error
		if start, err = parseDay(week); err != nil {
			return nil, err
		}
	}
	start = mondayOf(start)
	out := &RosterWeek{WeekStart: start.Format(dayLayout), People: []RosterPerson{}, Warnings: []string{}}
	settings, err := s.HRSettings(ctx)
	if err != nil {
		return nil, err
	}
	out.Shifts, out.NightAllowance = settings.Shifts, settings.NightAllowance
	if out.Holidays, err = s.Holidays(ctx, start, start.AddDate(0, 0, 6)); err != nil {
		return nil, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT (SELECT published_at FROM erp_roster_weeks WHERE week_start = $1)`, start).Scan(&out.PublishedAt); err != nil {
		return nil, err
	}
	// The Sunday before comes along: a late shift on it shortens Monday's rest.
	rows, err := s.pool.Query(ctx, `
		SELECT e.employee_no, TRIM(e.first_name || ' ' || e.last_name), e.job_title, COALESCE(dp.name, ''),
		       COALESCE((SELECT json_object_agg(r.work_date::text, r.shift_code) FROM erp_roster_days r
		         WHERE r.employee_id = e.id AND r.work_date BETWEEN $1::date - 1 AND $1::date + 6), '{}'),
		       COALESCE((SELECT json_object_agg(x.day::date::text, x.why) FROM (
		         SELECT g.day, CASE WHEN EXISTS (SELECT 1 FROM erp_suspensions sp WHERE sp.employee_id = e.id
		             AND g.day BETWEEN sp.starts_on AND sp.ends_on AND sp.outcome <> 'cancelled'
		             AND (sp.returned_on IS NULL OR g.day < sp.returned_on)) THEN 'suspended' ELSE 'leave' END AS why
		         FROM generate_series($1::date, $1::date + 6, '1 day') g(day)
		         WHERE EXISTS (SELECT 1 FROM erp_suspensions sp WHERE sp.employee_id = e.id AND g.day BETWEEN sp.starts_on AND sp.ends_on
		                 AND sp.outcome <> 'cancelled' AND (sp.returned_on IS NULL OR g.day < sp.returned_on))
		            OR EXISTS (SELECT 1 FROM erp_leave_requests lr WHERE lr.employee_id = e.id AND lr.status = 'approved'
		                 AND g.day BETWEEN lr.starts_on AND lr.ends_on)) x), '{}')
		FROM erp_employees e LEFT JOIN erp_departments dp ON dp.id = e.department_id
		WHERE e.status <> 'terminated' AND e.employment_type <> 'consultant' AND ($2 OR e.employee_no = ANY($3))
		ORDER BY 2`, start, d.HR, d.Team)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p RosterPerson
		var days, away []byte
		if err := rows.Scan(&p.EmployeeNo, &p.Name, &p.JobTitle, &p.Department, &days, &away); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(days, &p.Days); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(away, &p.Away); err != nil {
			return nil, err
		}
		out.Warnings = append(out.Warnings, RosterWarnings(p, start, settings.Shifts)...)
		delete(p.Days, start.AddDate(0, 0, -1).Format(dayLayout))
		out.People = append(out.People, p)
	}
	return out, rows.Err()
}

// RosterWarnings checks one person's week: no more than 48 hours, a day of rest,
// and 11 hours between two shifts.
func RosterWarnings(p RosterPerson, start time.Time, shifts []ShiftType) []string {
	var out []string
	on := func(i int) *ShiftType {
		day := start.AddDate(0, 0, i).Format(dayLayout)
		if p.Away[day] != "" {
			return nil
		}
		j := slices.IndexFunc(shifts, func(t ShiftType) bool { return t.Code == p.Days[day] })
		if j < 0 {
			return nil
		}
		return &shifts[j]
	}
	hours, worked := 0.0, 0
	for i := 0; i < 7; i++ {
		if t := on(i); t != nil {
			hours += t.Hours
			worked++
		}
		before, next := on(i-1), on(i)
		if before == nil || next == nil {
			continue
		}
		_, ended := before.span()
		begins, _ := next.span()
		if begins+24*60-ended < 11*60 {
			out = append(out, p.Name+": "+before.Name+" shift and then "+next.Name+" on "+
				start.AddDate(0, 0, i).Weekday().String()+", under 11 hours of rest")
		}
	}
	if hours > 48 {
		out = append(out, p.Name+": more than 48 hours in the week")
	}
	if worked == 7 {
		out = append(out, p.Name+": no day of rest")
	}
	return out
}

type RosterChange struct {
	EmployeeNo string `json:"employee_no"`
	Date       string `json:"date"`
	// Shift is a shift code, or empty for a day off.
	Shift string `json:"shift"`
}

// SetRoster saves changed days. Once a week is published its people are told of
// every later change.
func (s *Store) SetRoster(ctx context.Context, changes []RosterChange, d Desk) error {
	if len(changes) == 0 || len(changes) > 2000 {
		return ErrBadInput
	}
	settings, err := s.HRSettings(ctx)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		told := map[string]bool{}
		for _, ch := range changes {
			if !d.HR && !d.leads(ch.EmployeeNo) {
				return ErrForbidden
			}
			day, err := parseDay(ch.Date)
			if err != nil {
				return err
			}
			if day.Before(todayHR()) {
				return refuse("the roster cannot be changed for a day that has passed")
			}
			if ch.Shift != "" && !slices.ContainsFunc(settings.Shifts, func(t ShiftType) bool { return t.Code == ch.Shift }) {
				return ErrBadInput
			}
			p, err := findStaffer(ctx, tx, ch.EmployeeNo)
			if err != nil {
				return err
			}
			if ch.Shift == "" {
				_, err = tx.Exec(ctx, `DELETE FROM erp_roster_days WHERE employee_id = $1 AND work_date = $2`, p.id, day)
			} else {
				_, err = tx.Exec(ctx, `INSERT INTO erp_roster_days (employee_id, work_date, shift_code) VALUES ($1, $2, $3)
					ON CONFLICT (employee_id, work_date) DO UPDATE SET shift_code = EXCLUDED.shift_code, updated_at = NOW()`, p.id, day, ch.Shift)
			}
			if err != nil {
				return err
			}
			week := mondayOf(day)
			key := ch.EmployeeNo + week.Format(dayLayout)
			var published bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_roster_weeks WHERE week_start = $1)`, week).Scan(&published); err != nil {
				return err
			}
			if published && !told[key] {
				told[key] = true
				if err := notice(ctx, tx, p.id, "Your shifts changed in the week of "+dayText(week), "/me"); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// CopyRosterWeek fills a week from the one before it, for the people this desk
// plans. Days that passed and days already set are left alone.
func (s *Store) CopyRosterWeek(ctx context.Context, week string, d Desk) error {
	start, err := parseDay(week)
	if err != nil {
		return err
	}
	start = mondayOf(start)
	_, err = s.pool.Exec(ctx, `
		INSERT INTO erp_roster_days (employee_id, work_date, shift_code)
		SELECT r.employee_id, r.work_date + 7, r.shift_code FROM erp_roster_days r JOIN erp_employees e ON e.id = r.employee_id
		WHERE r.work_date BETWEEN $1::date - 7 AND $1::date - 1 AND r.work_date + 7 >= $4
		  AND e.status <> 'terminated' AND ($2 OR e.employee_no = ANY($3))
		ON CONFLICT DO NOTHING`, start, d.HR, d.Team, todayHR())
	return err
}

func (s *Store) PublishRoster(ctx context.Context, week string, d Desk) error {
	if !d.HR {
		return ErrForbidden
	}
	start, err := parseDay(week)
	if err != nil {
		return err
	}
	start = mondayOf(start)
	if start.AddDate(0, 0, 6).Before(todayHR()) {
		return refuse("that week has passed")
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO erp_roster_weeks (week_start, published_by_employee_no) VALUES ($1, $2)
			ON CONFLICT (week_start) DO UPDATE SET published_at = NOW(), published_by_employee_no = EXCLUDED.published_by_employee_no`,
			start, d.EmployeeNo); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO erp_notices (employee_id, title, link)
			SELECT DISTINCT employee_id, $2, '/me' FROM erp_roster_days WHERE work_date BETWEEN $1::date AND $1::date + 6`,
			start, "Your shifts for the week of "+dayText(start)+" are out")
		return err
	})
}

// MyShifts is the person's next two weeks, as far as they are published.
func (s *Store) MyShifts(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `
		SELECT r.work_date AS date, r.shift_code AS shift FROM erp_roster_days r JOIN erp_employees e ON e.id = r.employee_id
		JOIN erp_roster_weeks w ON r.work_date BETWEEN w.week_start AND w.week_start + 6
		WHERE e.employee_no = $1 AND r.work_date BETWEEN $2::date AND $2::date + 13 ORDER BY 1`, employeeNo, todayHR())
}
