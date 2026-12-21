package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What somebody sees and changes about themselves.

func (s *Store) MyTraining(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT c.name, en.status, en.enrolled_on, en.completed_on, en.expires_on, en.certificate_ref
		FROM erp_training_enrolments en JOIN erp_training_courses c ON c.id = en.course_id JOIN erp_employees e ON e.id = en.employee_id
		WHERE e.employee_no = $1 AND en.status <> 'cancelled' ORDER BY COALESCE(en.completed_on, en.enrolled_on) DESC`, employeeNo)
}

// myDetails are the few things about themselves people keep up to date. Pay,
// bank account, job and dates stay with HR.
var myDetails = []string{"address", "nextOfKin", "nextOfKinRelation", "emergencyContact", "emergencyPhone"}

func (s *Store) MyDetails(ctx context.Context, employeeNo string) (map[string]string, error) {
	emp, err := s.GetEmployee(ctx, employeeNo)
	if err != nil {
		return nil, err
	}
	out := map[string]string{"phone": "", "email": ""}
	if emp.Phone != nil {
		out["phone"] = *emp.Phone
	}
	if emp.Email != nil {
		out["email"] = *emp.Email
	}
	for _, key := range myDetails {
		v, _ := emp.Attrs[key].(string)
		out[key] = v
	}
	return out, nil
}

func (s *Store) UpdateMyDetails(ctx context.Context, employeeNo string, in map[string]string) (map[string]string, error) {
	changes := map[string]string{}
	for _, key := range myDetails {
		if v, ok := in[key]; ok {
			changes[key] = strings.TrimSpace(v)
		}
	}
	phone, hasPhone := in["phone"]
	phone = strings.TrimSpace(phone)
	for _, v := range changes {
		if len(v) > 300 {
			return nil, ErrBadInput
		}
	}
	if len(phone) > 40 || (len(changes) == 0 && !hasPhone) {
		return nil, ErrBadInput
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return nil, err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE erp_employees SET attrs = attrs || $2::jsonb, phone = CASE WHEN $3 THEN NULLIF($4, '') ELSE phone END,
		updated_at = NOW() WHERE employee_no = $1`, employeeNo, raw, hasPhone, phone)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.MyDetails(ctx, employeeNo)
}

// RaiseGrievance files a grievance where HR's Grievances list reads them. It
// goes to HR and not to the person's manager.
func (s *Store) RaiseGrievance(ctx context.Context, employeeNo, category, title, text string) error {
	_, err := s.recordGrievance(ctx, employeeNo, category, title, text, "")
	return err
}

// RecordGrievance is HR writing down a grievance somebody raised in person or
// on paper; it carries who wrote it down.
func (s *Store) RecordGrievance(ctx context.Context, employeeNo, category, title, text, recordedBy string) (string, error) {
	return s.recordGrievance(ctx, employeeNo, category, title, text, recordedBy)
}

// A grievance's title is optional, a short line HR's list can show.
func (s *Store) recordGrievance(ctx context.Context, employeeNo, category, title, text, recordedBy string) (string, error) {
	text = strings.TrimSpace(text)
	title = strings.Join(strings.Fields(title), " ")
	if text == "" || len(text) > 20000 || len([]rune(title)) > 80 ||
		!oneOf(category, "Pay", "Working conditions", "Harassment", "Discrimination", "Management", "Other") {
		return "", ErrBadInput
	}
	var ref string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := findStaffer(ctx, tx, employeeNo)
		if err != nil {
			return err
		}
		if ref, err = nextRef(ctx, tx, "GRV"); err != nil {
			return err
		}
		row := map[string]string{"_entity": "grievances", "reference": ref, "employee": p.name, "employeeNo": p.no,
			"category": category, "raisedOn": todayHR().Format(dayLayout), "status": "Open", "description": text}
		if recordedBy != "" {
			row["recordedBy"] = recordedBy
		}
		if title != "" {
			row["title"] = title
		}
		data, err := json.Marshal(row)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO erp_hr_module_records (module, status, data) VALUES ('helpdesk', 'Open', $1)`, data)
		return err
	})
	return ref, err
}

func (s *Store) MyGrievances(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT data->>'reference' AS reference, COALESCE(data->>'title', '') AS title, data->>'category' AS category, data->>'raisedOn' AS raised_on,
		data->>'status' AS status, COALESCE(data->>'resolution', '') AS resolution FROM erp_hr_module_records
		WHERE module = 'helpdesk' AND data->>'_entity' = 'grievances' AND data->>'employeeNo' = $1 ORDER BY created_at DESC`, employeeNo)
}

// ---------------------------------------------------------------------------
// Training for many at once
// ---------------------------------------------------------------------------

// AssignTraining books a course for several people. Those already booked are
// left as they are.
func (s *Store) AssignTraining(ctx context.Context, courseCode string, employeeNos []string, date string) (int, error) {
	day, err := parseDay(date)
	if err != nil || len(employeeNos) == 0 || len(employeeNos) > 1000 {
		return 0, ErrBadInput
	}
	if day.Before(todayHR()) {
		return 0, refuse("choose today or a later day")
	}
	booked := 0
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var name string
		if err := tx.QueryRow(ctx, `SELECT name FROM erp_training_courses WHERE code = UPPER($1) AND active`, courseCode).Scan(&name); err != nil {
			if err == pgx.ErrNoRows {
				return ErrNotFound
			}
			return err
		}
		tag, err := tx.Exec(ctx, `WITH made AS (
			INSERT INTO erp_training_enrolments (course_id, employee_id, started_on)
			SELECT c.id, e.id, $3 FROM erp_training_courses c, erp_employees e
			WHERE c.code = UPPER($1) AND e.employee_no = ANY($2) AND e.status <> 'terminated' ON CONFLICT DO NOTHING RETURNING employee_id)
			INSERT INTO erp_notices (employee_id, title, link) SELECT employee_id, $4, '/me' FROM made`,
			courseCode, employeeNos, day, "You are booked on "+name+", "+dayText(day))
		booked = int(tag.RowsAffected())
		return err
	})
	if err == nil && booked == 0 {
		return 0, refuse("they are already booked on this course")
	}
	return booked, err
}

// NextPayDay is the next pay day on or after today under HR's pay-day
// setting, as yyyy-mm-dd; empty while HR has not set one.
func (s *Store) NextPayDay(ctx context.Context) (string, error) {
	set, err := s.HRSettings(ctx)
	if err != nil || set.PayDay == "" {
		return "", err
	}
	today := todayHR()
	from := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	holidays, err := s.Holidays(ctx, from.AddDate(0, -1, 0), from.AddDate(0, 3, 0))
	if err != nil {
		return "", err
	}
	ww := s.workingWeek()
	off := func(d time.Time) bool {
		_, holiday := holidays[d.Format("2006-01-02")]
		return !ww[d.Weekday()] || holiday
	}
	for m := 0; m < 2; m++ {
		d := payDayIn(from.AddDate(0, m, 0), set.PayDay, off)
		if !d.Before(time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)) {
			return d.Format("2006-01-02"), nil
		}
	}
	return "", nil
}

// payDayIn is the pay day in the month starting on first: the set day (or the
// month's last day), moved back past days off.
func payDayIn(first time.Time, rule string, off func(time.Time) bool) time.Time {
	last := first.AddDate(0, 1, -1)
	d := last
	if n, err := strconv.Atoi(rule); err == nil && n < last.Day() {
		d = first.AddDate(0, 0, n-1)
	}
	for i := 0; i < 14 && off(d); i++ {
		d = d.AddDate(0, 0, -1)
	}
	return d
}

// MyDocumentsMissing is what the caller's staff file still lacks, checked as
// the HR app checks every file.
func (s *Store) MyDocumentsMissing(ctx context.Context, employeeNo string) ([]string, error) {
	emp, err := s.GetEmployee(ctx, employeeNo)
	if err != nil {
		return nil, err
	}
	has := func(keys ...string) bool {
		for _, k := range keys {
			if v, ok := emp.Attrs[k]; ok && strings.TrimSpace(fmt.Sprint(v)) != "" && v != nil {
				return true
			}
		}
		return false
	}
	var contract bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_hr_module_records
		WHERE module = 'contracts' AND COALESCE(data->>'status', '') !~* '(cancel|void)'
		  AND lower(trim(COALESCE(NULLIF(data->>'employeeCode', ''), NULLIF(data->>'employee', ''), data->>'employeeName', ''))) IN (lower($1), lower($2)))`,
		emp.EmployeeNo, strings.TrimSpace(emp.FirstName+" "+emp.LastName)).Scan(&contract); err != nil {
		return nil, err
	}
	phone := emp.Phone != nil && strings.TrimSpace(*emp.Phone) != ""
	out := []string{}
	for _, item := range []struct {
		label string
		done  bool
	}{
		{"Photo", has("photo")},
		{"Contract or signed document", contract || has("attachments")},
		{"Start date", emp.HireDate != nil},
		{"Phone", phone || has("phone")},
		{"National ID", has("nationalId")},
		{"TIN", has("tin")},
		{"NSSF number", has("nssfNumber")},
		{"Emergency contact", has("emergencyContact", "emergencyPhone")},
		{"Next of kin", has("nextOfKin")},
		{"Bank details", has("accountNumber", "bankAccount")},
	} {
		if !item.done {
			out = append(out, item.label)
		}
	}
	return out, nil
}
