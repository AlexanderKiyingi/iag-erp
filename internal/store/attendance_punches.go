package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// DevicePunchInput is one punch from an attendance device, as
// iag-access-devices forwards it. The service has already turned the device's
// user ID into an HR employee number; HR never sees device user IDs.
type DevicePunchInput struct {
	EmployeeNo     string `json:"employee_no"`
	DeviceSerial   string `json:"device_serial"`
	DeviceEventKey string `json:"device_event_key"`
	PunchedAt      string `json:"punched_at"` // RFC 3339, with offset
	Direction      string `json:"direction"`  // in | out | "" (unknown)
	VerifyMode     string `json:"verify_mode"`
	DeviceName     string `json:"device_name"`
	Site           string `json:"site"`
}

// DevicePunchRejection says why one punch was not stored, so the sender can
// mark it and stop resending it.
type DevicePunchRejection struct {
	DeviceSerial   string `json:"device_serial"`
	DeviceEventKey string `json:"device_event_key"`
	Reason         string `json:"reason"` // unknown_employee | bad_input
}

type DevicePunchResult struct {
	Accepted   int                    `json:"accepted"`
	Duplicates int                    `json:"duplicates"`
	Rejected   []DevicePunchRejection `json:"rejected"`
	// DaysUpdated counts the attendance days whose clock-in or clock-out
	// was worked out again. Days HR has locked are not among them.
	DaysUpdated int `json:"days_updated"`
}

// AttendancePunch is a stored punch, as the HR app shows it on a day.
type AttendancePunch struct {
	ID           uuid.UUID `json:"id"`
	EmployeeNo   string    `json:"employee_no"`
	DeviceSerial string    `json:"device_serial"`
	PunchedAt    time.Time `json:"punched_at"`
	WorkDate     string    `json:"work_date"`
	Direction    string    `json:"direction"`
	VerifyMode   string    `json:"verify_mode"`
	DeviceName   string    `json:"device_name"`
	Site         string    `json:"site"`
}

// MaxDevicePunchBatch bounds one request. A device that was offline for a
// week sends more than this, but the sender splits its backlog into batches.
const MaxDevicePunchBatch = 1000

// duplicateWindow collapses repeat punches. Someone who presses their finger
// twice in a row should not get a one-minute working day.
const duplicateWindow = 2 * time.Minute

type punchDay struct {
	employeeID uuid.UUID
	workDate   string
}

/*
RecordDevicePunches stores punches and works out the affected days again.

Each punch is stored once: a resend of the same (device_serial,
device_event_key) is counted as a duplicate and changes nothing. A punch for an
employee number HR does not know is rejected, not stored: the punch table
references the employee, and inventing one is not HR's to do.

The work date is the punch's local date in the work timezone. Shifts that cross
midnight are not yet considered (see ATTENDANCE_ACCESS_DEVICES_PLAN.md,
decision 7): a 22:00-06:00 shift currently shows as two days.
*/
func (s *Store) RecordDevicePunches(ctx context.Context, punches []DevicePunchInput) (DevicePunchResult, error) {
	res := DevicePunchResult{Rejected: []DevicePunchRejection{}}
	if len(punches) == 0 {
		return res, nil
	}
	if len(punches) > MaxDevicePunchBatch {
		return res, fmt.Errorf("%w: at most %d punches per request", ErrBadInput, MaxDevicePunchBatch)
	}

	// Resolve employee numbers in one query.
	nos := make([]string, 0, len(punches))
	for _, p := range punches {
		nos = append(nos, strings.TrimSpace(p.EmployeeNo))
	}
	ids := map[string]uuid.UUID{}
	rows, err := s.pool.Query(ctx, `SELECT employee_no, id FROM erp_employees WHERE employee_no = ANY($1)`, nos)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var no string
		var id uuid.UUID
		if err := rows.Scan(&no, &id); err != nil {
			rows.Close()
			return res, err
		}
		ids[no] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	affected := map[punchDay]bool{}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, p := range punches {
		serial := strings.TrimSpace(p.DeviceSerial)
		key := strings.TrimSpace(p.DeviceEventKey)
		reject := func(reason string) {
			res.Rejected = append(res.Rejected, DevicePunchRejection{DeviceSerial: serial, DeviceEventKey: key, Reason: reason})
		}
		at, perr := time.Parse(time.RFC3339, strings.TrimSpace(p.PunchedAt))
		dir := strings.ToLower(strings.TrimSpace(p.Direction))
		if serial == "" || key == "" || perr != nil || (dir != "in" && dir != "out" && dir != "") {
			reject("bad_input")
			continue
		}
		empID, ok := ids[strings.TrimSpace(p.EmployeeNo)]
		if !ok {
			reject("unknown_employee")
			continue
		}
		workDate := s.localWorkDate(at)
		tag, err := tx.Exec(ctx, `
			INSERT INTO erp_attendance_punches
				(employee_id, device_serial, device_event_key, punched_at, work_date,
				 direction, verify_mode, device_name, site)
			VALUES ($1, $2, $3, $4, $5::date, $6, $7, $8, $9)
			ON CONFLICT (device_serial, device_event_key) DO NOTHING`,
			empID, serial, key, at.UTC(), workDate, dir,
			strings.TrimSpace(p.VerifyMode), strings.TrimSpace(p.DeviceName), strings.TrimSpace(p.Site))
		if err != nil {
			return res, err
		}
		if tag.RowsAffected() == 0 {
			res.Duplicates++
			continue
		}
		res.Accepted++
		affected[punchDay{employeeID: empID, workDate: workDate}] = true
	}

	days := make([]punchDay, 0, len(affected))
	for d := range affected {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool {
		if days[i].workDate != days[j].workDate {
			return days[i].workDate < days[j].workDate
		}
		return days[i].employeeID.String() < days[j].employeeID.String()
	})
	for _, d := range days {
		updated, err := s.deriveDayFromPunches(ctx, tx, d)
		if err != nil {
			return res, err
		}
		if updated {
			res.DaysUpdated++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	return res, nil
}

type storedPunch struct {
	at         time.Time
	direction  string
	verifyMode string
	deviceName string
	site       string
}

// dayClocks works out a day's clock-in and clock-out from its punches.
//
// The first "in" is the clock-in and the last "out" the clock-out. Devices
// with no direction (a single terminal at the door) give neither, so then the
// first punch is the clock-in and the last the clock-out, but only if it comes
// more than duplicateWindow after the first. A lone punch is a clock-in with
// no clock-out yet.
func dayClocks(punches []storedPunch) (in, out *time.Time) {
	if len(punches) == 0 {
		return nil, nil
	}
	sort.Slice(punches, func(i, j int) bool { return punches[i].at.Before(punches[j].at) })
	for i := range punches {
		if punches[i].direction == "in" {
			t := punches[i].at
			in = &t
			break
		}
	}
	for i := len(punches) - 1; i >= 0; i-- {
		if punches[i].direction == "out" {
			t := punches[i].at
			out = &t
			break
		}
	}
	if in == nil {
		for i := range punches {
			if punches[i].direction == "" {
				t := punches[i].at
				in = &t
				break
			}
		}
	}
	if out == nil {
		for i := len(punches) - 1; i >= 0; i-- {
			if punches[i].direction == "" {
				t := punches[i].at
				if in != nil && t.Sub(*in) > duplicateWindow {
					out = &t
				}
				break
			}
		}
	}
	if in != nil && out != nil && !out.After(*in) {
		// An "out" before the first "in" (a forgotten punch the day before,
		// dated today): keep the clock-in, leave the clock-out open for HR.
		out = nil
	}
	return in, out
}

// deriveDayFromPunches writes the day's row from its punches, unless HR has
// locked it. Clocks only widen: an existing earlier clock-in (a phone check-in,
// say) is kept, and so is an existing later clock-out. Running this twice
// gives the same row.
func (s *Store) deriveDayFromPunches(ctx context.Context, tx pgx.Tx, d punchDay) (bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT punched_at, direction, verify_mode, device_name, site
		FROM erp_attendance_punches
		WHERE employee_id = $1 AND work_date = $2::date
		ORDER BY punched_at`, d.employeeID, d.workDate)
	if err != nil {
		return false, err
	}
	var punches []storedPunch
	for rows.Next() {
		var p storedPunch
		if err := rows.Scan(&p.at, &p.direction, &p.verifyMode, &p.deviceName, &p.site); err != nil {
			rows.Close()
			return false, err
		}
		punches = append(punches, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	in, out := dayClocks(punches)
	if in == nil && out == nil {
		return false, nil
	}
	first := punches[0]
	method := "biometric"
	switch strings.ToLower(first.verifyMode) {
	case "card":
		method = "card"
	case "pin", "password":
		method = "pin"
	}
	note := strings.TrimSpace(strings.Join(nonEmpty(first.deviceName, first.verifyMode), " · "))

	tag, err := tx.Exec(ctx, `
		INSERT INTO erp_attendance_records
			(employee_id, work_date, clock_in, clock_out, status, location, method,
			 verification_note, source)
		VALUES ($1, $2::date, $3, $4, 'present', $5, $6, $7, 'device')
		ON CONFLICT (employee_id, work_date) DO UPDATE SET
		  clock_in = CASE
		    WHEN erp_attendance_records.clock_in IS NULL THEN EXCLUDED.clock_in
		    WHEN EXCLUDED.clock_in IS NULL THEN erp_attendance_records.clock_in
		    ELSE LEAST(erp_attendance_records.clock_in, EXCLUDED.clock_in) END,
		  clock_out = CASE
		    WHEN erp_attendance_records.clock_out IS NULL THEN EXCLUDED.clock_out
		    WHEN EXCLUDED.clock_out IS NULL THEN erp_attendance_records.clock_out
		    ELSE GREATEST(erp_attendance_records.clock_out, EXCLUDED.clock_out) END,
		  location = COALESCE(NULLIF(erp_attendance_records.location, ''), EXCLUDED.location),
		  method = COALESCE(NULLIF(erp_attendance_records.method, ''), EXCLUDED.method),
		  verification_note = COALESCE(NULLIF(erp_attendance_records.verification_note, ''), EXCLUDED.verification_note),
		  source = COALESCE(NULLIF(erp_attendance_records.source, ''), EXCLUDED.source)
		WHERE NOT erp_attendance_records.locked_by_hr`,
		d.employeeID, d.workDate, in, out, first.site, method, note)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func nonEmpty(vals ...string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

// ListAttendancePunches returns one employee's punches for one work date,
// oldest first. It is the evidence behind the day's clock-in and clock-out.
func (s *Store) ListAttendancePunches(ctx context.Context, employeeNo, workDate string) ([]AttendancePunch, error) {
	if strings.TrimSpace(employeeNo) == "" {
		return nil, ErrBadInput
	}
	if _, err := time.Parse("2006-01-02", workDate); err != nil {
		return nil, ErrBadInput
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.id, e.employee_no, p.device_serial, p.punched_at, p.work_date::text,
		       p.direction, p.verify_mode, p.device_name, p.site
		FROM erp_attendance_punches p
		JOIN erp_employees e ON e.id = p.employee_id
		WHERE e.employee_no = $1 AND p.work_date = $2::date
		ORDER BY p.punched_at`, strings.TrimSpace(employeeNo), workDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AttendancePunch{}
	for rows.Next() {
		var p AttendancePunch
		if err := rows.Scan(&p.ID, &p.EmployeeNo, &p.DeviceSerial, &p.PunchedAt, &p.WorkDate,
			&p.Direction, &p.VerifyMode, &p.DeviceName, &p.Site); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
