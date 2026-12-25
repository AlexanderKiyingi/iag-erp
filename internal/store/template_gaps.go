package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------------------
// Attendance corrections
// ---------------------------------------------------------------------------

type AttendanceCorrection struct {
	// ClockIn and ClockOut are RFC 3339. An empty clock-out keeps the one
	// logged; Absent clears both times. Note (why) is required.
	ClockIn  string `json:"clock_in"`
	ClockOut string `json:"clock_out"`
	Absent   bool   `json:"absent"`
	Note     string `json:"note"`
}

// AttendanceOwner is whose day a record is, for the caller's scope check.
func (s *Store) AttendanceOwner(ctx context.Context, id uuid.UUID) (string, error) {
	var no string
	err := s.pool.QueryRow(ctx, `SELECT e.employee_no FROM erp_attendance_records a JOIN erp_employees e ON e.id = a.employee_id
		WHERE a.id = $1`, id).Scan(&no)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return no, err
}

// CorrectAttendance changes a day's times, keeping the first times it replaced
// so the day shows as corrected and the correction can be undone.
func (s *Store) CorrectAttendance(ctx context.Context, id uuid.UUID, in AttendanceCorrection, actor string) (*AttendanceRecord, error) {
	if actor == "" {
		return nil, ErrForbidden
	}
	var clockIn, clockOut *time.Time
	status := "absent"
	if !in.Absent {
		for _, p := range []struct {
			raw string
			to  **time.Time
		}{{in.ClockIn, &clockIn}, {in.ClockOut, &clockOut}} {
			if strings.TrimSpace(p.raw) == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339, p.raw)
			if err != nil {
				return nil, ErrBadInput
			}
			*p.to = &t
		}
		if clockIn == nil {
			return nil, refuse("give the time they came in, or mark the day absent")
		}
		if clockOut != nil && !clockOut.After(*clockIn) {
			return nil, refuse("they cannot leave before they arrive")
		}
		status = "present"
	}
	note := strings.Join(strings.Fields(in.Note), " ")
	if note == "" || len(note) > 300 {
		return nil, refuse("say why the times are being corrected")
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var no, current string
		err := tx.QueryRow(ctx, `SELECT e.employee_no, a.status FROM erp_attendance_records a JOIN erp_employees e ON e.id = a.employee_id
			WHERE a.id = $1 FOR UPDATE OF a`, id).Scan(&no, &current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if sameNo(no, actor) {
			return refuse("somebody else has to correct your own times")
		}
		if current == "leave" {
			return refuse("that day is leave; change the leave instead")
		}
		_, err = tx.Exec(ctx, `UPDATE erp_attendance_records SET
			original_clock_in = CASE WHEN corrected_at IS NULL THEN clock_in ELSE original_clock_in END,
			original_clock_out = CASE WHEN corrected_at IS NULL THEN clock_out ELSE original_clock_out END,
			original_status = CASE WHEN corrected_at IS NULL THEN status ELSE original_status END,
			clock_in = $2, clock_out = CASE WHEN $4 = 'absent' THEN NULL ELSE COALESCE($3, clock_out) END, status = $4,
			corrected_at = NOW(), corrected_by_employee_no = $5, correction_note = $6
			WHERE id = $1`, id, clockIn, clockOut, status, actor, note)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.attendanceByID(ctx, id)
}

// UndoAttendanceCorrection puts back the times a correction replaced.
func (s *Store) UndoAttendanceCorrection(ctx context.Context, id uuid.UUID, actor string) (*AttendanceRecord, error) {
	if actor == "" {
		return nil, ErrForbidden
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var no string
		var corrected *time.Time
		err := tx.QueryRow(ctx, `SELECT e.employee_no, a.corrected_at FROM erp_attendance_records a JOIN erp_employees e ON e.id = a.employee_id
			WHERE a.id = $1 FOR UPDATE OF a`, id).Scan(&no, &corrected)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if sameNo(no, actor) {
			return refuse("somebody else has to change your own times")
		}
		if corrected == nil {
			return refuse("that day was not corrected")
		}
		_, err = tx.Exec(ctx, `UPDATE erp_attendance_records SET clock_in = original_clock_in, clock_out = original_clock_out,
			status = COALESCE(NULLIF(original_status, ''), status),
			original_clock_in = NULL, original_clock_out = NULL, original_status = '',
			corrected_at = NULL, corrected_by_employee_no = '', correction_note = '', correction_undone_at = NOW()
			WHERE id = $1`, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.attendanceByID(ctx, id)
}

func (s *Store) attendanceByID(ctx context.Context, id uuid.UUID) (*AttendanceRecord, error) {
	rows, err := s.listAttendance(ctx, `a.id = $1`, []any{id}, 1, 0)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	return &rows[0], nil
}

// ---------------------------------------------------------------------------
// Leave moved back to waiting
// ---------------------------------------------------------------------------

// ReopenLeaveRequest puts a decided request back to waiting: the balance gives
// back what it took, the approval chain starts again, and the person is told.
// Leave that has already started is changed by a new request, not reopened.
func (s *Store) ReopenLeaveRequest(ctx context.Context, id uuid.UUID, note, actor string) (*LeaveRequest, error) {
	if actor == "" {
		return nil, ErrForbidden
	}
	note = strings.TrimSpace(note)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var employeeID, leaveTypeID uuid.UUID
	var no, status string
	var start time.Time
	err = tx.QueryRow(ctx, `SELECT lr.employee_id, lr.leave_type_id, e.employee_no, lr.status, lr.starts_on
		FROM erp_leave_requests lr JOIN erp_employees e ON e.id = lr.employee_id WHERE lr.id = $1 FOR UPDATE OF lr`, id).
		Scan(&employeeID, &leaveTypeID, &no, &status, &start)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if sameNo(no, actor) {
		return nil, refuse("somebody else has to reopen your own leave")
	}
	if status != "approved" && status != "rejected" {
		return nil, refuse("only an approved or declined request can go back to waiting")
	}
	if start.Before(todayHR()) {
		return nil, refuse("that leave has started; record the change as a new request")
	}
	reason := "Moved back to waiting"
	if note != "" {
		reason += ": " + note
	}
	if _, err := tx.Exec(ctx, `UPDATE erp_leave_requests SET status = 'pending', chain_stage = '', approver_ref = NULL,
		decided_at = NULL, decided_by_employee_id = NULL, decision_note = $2 WHERE id = $1`, id, reason); err != nil {
		return nil, err
	}
	bal, err := s.RecomputeLeaveBalanceTx(ctx, tx, employeeID, leaveTypeID, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if err := s.PublishLeaveBalanceTx(ctx, tx, bal); err != nil {
		return nil, err
	}
	if err := notice(ctx, tx, &employeeID, "Your leave from "+dayText(start)+" is waiting for a decision again", "/me"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	_ = s.ReconcileEmployeeLeaveStatus(ctx, employeeID)
	return s.getLeaveRequestByID(ctx, id)
}

// ---------------------------------------------------------------------------
// A note about a day's attendance
// ---------------------------------------------------------------------------

// AttendanceNote asks somebody to explain a day, on their bell. Once a day for
// the same date, so pressing twice does not ask twice.
func (s *Store) AttendanceNote(ctx context.Context, employeeNo, date, kind, detail string) (ReminderResult, error) {
	var out ReminderResult
	day, err := parseDay(date)
	if err != nil {
		return out, err
	}
	kind, detail = strings.Join(strings.Fields(kind), " "), strings.Join(strings.Fields(detail), " ")
	if kind == "" || len(kind) > 60 || len(detail) > 300 {
		return out, ErrBadInput
	}
	title := fmt.Sprintf("Please explain %s: %s", dayText(day), kind)
	if detail != "" {
		title += ". " + detail
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := findStaffer(ctx, tx, employeeNo)
		if err != nil {
			return err
		}
		var asked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_notices WHERE employee_id = $1 AND title LIKE $2 AND created_at::date = CURRENT_DATE)`,
			p.id, fmt.Sprintf("Please explain %s:%%", dayText(day))).Scan(&asked); err != nil {
			return err
		}
		if asked {
			out.AlreadySent = 1
			return nil
		}
		out.Sent = 1
		return notice(ctx, tx, p.id, title, "/me")
	})
	return out, err
}

// ---------------------------------------------------------------------------
// Casual days: approve everything waiting
// ---------------------------------------------------------------------------

type ApprovedDays struct {
	Days  int      `json:"days"`
	Dates []string `json:"dates"`
}

// ApproveWaitingCasualDays approves every recorded day up to today that is
// waiting, except the ones the approver recorded: a day needs two people.
func (s *Store) ApproveWaitingCasualDays(ctx context.Context, actor string, sc CasualScope) (ApprovedDays, error) {
	out := ApprovedDays{Dates: []string{}}
	if actor == "" {
		return out, ErrForbidden
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE erp_casual_days x SET approved_at = NOW(), approved_by_employee_no = $1
			FROM erp_casual_workers c LEFT JOIN erp_departments d ON d.id = c.department_id
			WHERE c.id = x.casual_id AND x.approved_at IS NULL AND x.voucher_id IS NULL AND x.work_date <= $2
			  AND x.recorded_by_employee_no <> $1 AND ($3 OR d.code = ANY($4))
			RETURNING x.work_date`, actor, todayHR(), sc.All, sc.args()[2])
		if err != nil {
			return err
		}
		days, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, d := range days {
			out.Days++
			if k := d.Format(dayLayout); !seen[k] {
				seen[k] = true
				out.Dates = append(out.Dates, k)
			}
		}
		if out.Days == 0 {
			return refuse("there is nothing to approve: somebody other than who recorded a day has to approve it")
		}
		// Approved wages go to Finance to pay, in the same step.
		if s.StaffPaymentsInFinance() {
			return handOverCasualDays(ctx, tx, nil)
		}
		return nil
	})
	if err != nil {
		return ApprovedDays{Dates: []string{}}, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Performance: calibration and starting again
// ---------------------------------------------------------------------------

// CalibrateReview sets the agreed rating while the review is at calibration.
// A rating different from the manager's needs a reason.
func (s *Store) CalibrateReview(ctx context.Context, id uuid.UUID, rating float64, reason, actor string) (*PerformanceReview, error) {
	if actor == "" {
		return nil, ErrForbidden
	}
	if rating < 1 || rating > 5 {
		return nil, ErrBadInput
	}
	reason = strings.TrimSpace(reason)
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var no, status string
		var current *float64
		err := tx.QueryRow(ctx, `SELECT e.employee_no, r.status, r.overall_rating FROM erp_performance_reviews r
			JOIN erp_employees e ON e.id = r.employee_id WHERE r.id = $1 FOR UPDATE OF r`, id).Scan(&no, &status, &current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if sameNo(no, actor) {
			return refuse("somebody else has to calibrate your own review")
		}
		if status != "calibration" {
			return refuse("only a review at calibration can be calibrated")
		}
		if (current == nil || *current != rating) && reason == "" {
			return refuse("say why the rating changes")
		}
		_, err = tx.Exec(ctx, `UPDATE erp_performance_reviews SET overall_rating = $2,
			calibration_note = CASE WHEN $3 = '' THEN calibration_note ELSE $3 END,
			calibrated_by_employee_no = $4, calibrated_at = NOW(), updated_at = NOW() WHERE id = $1`, id, rating, reason, actor)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetReview(ctx, id)
}

// ResetReview starts a review again from draft: rating, comments and
// competency scores cleared, signatures voided (they stay on record). An
// acknowledged review is finished and stays as it is.
func (s *Store) ResetReview(ctx context.Context, id uuid.UUID, actor string) (*PerformanceReview, error) {
	if actor == "" {
		return nil, ErrForbidden
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var no, status string
		err := tx.QueryRow(ctx, `SELECT e.employee_no, r.status FROM erp_performance_reviews r
			JOIN erp_employees e ON e.id = r.employee_id WHERE r.id = $1 FOR UPDATE OF r`, id).Scan(&no, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if sameNo(no, actor) {
			return refuse("somebody else has to reset your own review")
		}
		switch status {
		case "acknowledged", "cancelled":
			return refuse("a review that is %s cannot be started again", status)
		case "draft":
			return refuse("the review is already a draft")
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_performance_reviews SET status = 'draft', overall_rating = NULL,
			self_comments = '', manager_comments = '', calibration_note = '', calibrated_by_employee_no = '', calibrated_at = NULL,
			submitted_at = NULL, shared_at = NULL, reset_by_employee_no = $2, reset_at = NOW(), updated_at = NOW() WHERE id = $1`, id, actor); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM erp_review_ratings WHERE review_id = $1`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE erp_review_signatures SET voided_at = NOW() WHERE review_id = $1 AND voided_at IS NULL`, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetReview(ctx, id)
}
