package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"iag-erp/backend/internal/notify"
)

// Reports people put together themselves, and the days they want a reminder to
// open one. What a report shows is worked out when it is opened, from what its
// reader may see, so neither the record nor the email holds any figures.

func (s *Store) ListSavedReports(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRow(ctx, s.pool, `SELECT
		(SELECT COALESCE(json_agg(r ORDER BY r.name), '[]') FROM (SELECT sr.id, sr.name, sr.definition, sr.updated_at FROM erp_saved_reports sr
		   JOIN erp_employees e ON e.id = sr.employee_id WHERE e.employee_no = $1) r) AS reports,
		(SELECT COALESCE(json_agg(r ORDER BY r.next_on), '[]') FROM (SELECT sc.id, sc.report_key, sc.saved_report_id, sc.title, sc.frequency, sc.next_on, sc.last_sent_on
		   FROM erp_report_schedules sc JOIN erp_employees e ON e.id = sc.employee_id WHERE e.employee_no = $1) r) AS schedules`, employeeNo)
}

func (s *Store) SaveReport(ctx context.Context, id *uuid.UUID, name string, definition json.RawMessage, employeeNo string) (uuid.UUID, error) {
	var saved uuid.UUID
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 120 || len(definition) == 0 || len(definition) > 20000 || definition[0] != '{' {
		return saved, ErrBadInput
	}
	var err error
	if id == nil {
		err = s.pool.QueryRow(ctx, `INSERT INTO erp_saved_reports (employee_id, name, definition)
			SELECT id, $2, $3 FROM erp_employees WHERE employee_no = $1 RETURNING id`, employeeNo, name, definition).Scan(&saved)
	} else {
		err = s.pool.QueryRow(ctx, `UPDATE erp_saved_reports r SET name = $2, definition = $3, updated_at = NOW() FROM erp_employees e
			WHERE r.id = $4 AND e.id = r.employee_id AND e.employee_no = $1 RETURNING r.id`, employeeNo, name, definition, id).Scan(&saved)
	}
	if err == pgx.ErrNoRows {
		err = ErrNotFound
	}
	return saved, err
}

// DeleteReportRow removes one of the person's own saved reports or schedules.
func (s *Store) DeleteReportRow(ctx context.Context, schedule bool, id uuid.UUID, employeeNo string) error {
	table := "erp_saved_reports"
	if schedule {
		table = "erp_report_schedules"
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM `+table+` r USING erp_employees e WHERE r.id = $1 AND e.id = r.employee_id AND e.employee_no = $2`, id, employeeNo)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

type ScheduleInput struct {
	ReportKey     string     `json:"report_key"`
	SavedReportID *uuid.UUID `json:"saved_report_id"`
	Title         string     `json:"title"`
	Frequency     string     `json:"frequency"`
}

// nextReportDay is the next day a schedule falls on: tomorrow, the next Monday,
// or the first of the next month.
func nextReportDay(frequency string, from time.Time) time.Time {
	switch frequency {
	case "weekly":
		return mondayOf(from).AddDate(0, 0, 7)
	case "monthly":
		return time.Date(from.Year(), from.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	}
	return from.AddDate(0, 0, 1)
}

func (s *Store) ScheduleReport(ctx context.Context, in ScheduleInput, employeeNo string) error {
	in.Title = strings.Join(strings.Fields(in.Title), " ")
	if in.Title == "" || len(in.Title) > 120 || len(in.ReportKey) > 60 || !oneOf(in.Frequency, "daily", "weekly", "monthly") ||
		(in.ReportKey == "") == (in.SavedReportID == nil) {
		return ErrBadInput
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO erp_report_schedules (employee_id, report_key, saved_report_id, title, frequency, next_on)
		SELECT e.id, $2, $3, $4, $5, $6 FROM erp_employees e WHERE e.employee_no = $1
		AND ($3::uuid IS NULL OR EXISTS (SELECT 1 FROM erp_saved_reports r WHERE r.id = $3 AND r.employee_id = e.id))`,
		employeeNo, in.ReportKey, in.SavedReportID, in.Title, in.Frequency, nextReportDay(in.Frequency, todayHR()))
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// SendDueReports tells people a report they asked for is ready to open, on the
// bell and, when email is set up, by email.
func (s *Store) SendDueReports(ctx context.Context, mail Mailer, appURL string) error {
	rows, err := s.pool.Query(ctx, `SELECT sc.id, sc.report_key, sc.saved_report_id, sc.title, sc.frequency, e.id, e.first_name, COALESCE(e.email, ''), e.status
		FROM erp_report_schedules sc JOIN erp_employees e ON e.id = sc.employee_id WHERE sc.next_on <= $1`, todayHR())
	if err != nil {
		return err
	}
	type due struct {
		id, person               uuid.UUID
		saved                    *uuid.UUID
		key, title, frequency    string
		firstName, email, status string
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (due, error) {
		var d due
		return d, row.Scan(&d.id, &d.key, &d.saved, &d.title, &d.frequency, &d.person, &d.firstName, &d.email, &d.status)
	})
	if err != nil {
		return err
	}
	for _, d := range list {
		today := todayHR()
		link := "/reports?tab=library&report=" + d.key
		if d.saved != nil {
			link = "/reports?tab=custom"
		}
		claimed := false
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			// Moved on first, so a second instance does not send it again.
			tag, err := tx.Exec(ctx, `UPDATE erp_report_schedules SET next_on = $2, last_sent_on = $3 WHERE id = $1 AND next_on <= $3`,
				d.id, nextReportDay(d.frequency, today), today)
			if err != nil || tag.RowsAffected() == 0 || !oneOf(d.status, "active", "probation", "on_leave") {
				return err
			}
			claimed = true
			return notice(ctx, tx, &d.person, "Your report is ready: "+d.title, link)
		})
		if err != nil {
			return err
		}
		if !claimed || d.email == "" || appURL == "" {
			continue
		}
		// The bell has it already, so a failed email is not worth stopping for.
		_ = mail.PublishEmail(ctx, fmt.Sprintf("erp.report:%s:%s", d.id, today.Format(dayLayout)), d.email, notify.TemplateAlert, map[string]string{
			"Title": "Your report is ready: " + d.title, "Body": "Hello " + d.firstName + ",\n\nOpen it in the HR app: " + appURL + link})
	}
	return nil
}
