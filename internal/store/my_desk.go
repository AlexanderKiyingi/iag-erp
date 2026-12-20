package store

import (
	"context"
	"encoding/json"
	"strings"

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
func (s *Store) RaiseGrievance(ctx context.Context, employeeNo, category, text string) error {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 20000 ||
		!oneOf(category, "Pay", "Working conditions", "Harassment", "Discrimination", "Management", "Other") {
		return ErrBadInput
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := findStaffer(ctx, tx, employeeNo)
		if err != nil {
			return err
		}
		ref, err := nextRef(ctx, tx, "GRV")
		if err != nil {
			return err
		}
		data, err := json.Marshal(map[string]string{"_entity": "grievances", "reference": ref, "employee": p.name, "employeeNo": p.no,
			"category": category, "raisedOn": todayHR().Format(dayLayout), "status": "Open", "description": text})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO erp_hr_module_records (module, status, data) VALUES ('helpdesk', 'Open', $1)`, data)
		return err
	})
}

func (s *Store) MyGrievances(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT data->>'reference' AS reference, data->>'category' AS category, data->>'raisedOn' AS raised_on,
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
