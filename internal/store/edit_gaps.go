package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Editing training courses, draft job positions (requisitions) and draft
// performance cycles.
//
// Every update here MERGES: a field the caller did not send keeps its value.
// An earlier partial PATCH wiped the unnamed fields of whole records, so each
// input carries Present, the set of keys that were in the request body, and
// only those keys are written. Present is filled by the handler; it is never
// part of the JSON.

// PatchCourseInput is the editable part of a course. The code is the course's
// identity (enrolments, certificates and reports quote it) and is not editable.
type PatchCourseInput struct {
	Name           *string  `json:"name"`
	Provider       *string  `json:"provider"`
	Description    *string  `json:"description"`
	DurationHours  *float64 `json:"duration_hours"`
	Mandatory      *bool    `json:"mandatory"`
	ValidityMonths *int     `json:"validity_months"`
	// Status is "Active" or "Inactive", the same words the app shows. Active
	// (a boolean) is accepted too.
	Status  *string         `json:"status"`
	Active  *bool           `json:"active"`
	Present map[string]bool `json:"-"`
}

// UpdateCourse edits a course and/or switches it on or off. A course that is
// switched off is kept (its enrolments and certificates still point at it) but
// can no longer be enrolled onto.
func (s *Store) UpdateCourse(ctx context.Context, id uuid.UUID, in PatchCourseInput) (*TrainingCourse, error) {
	cur, err := s.GetCourse(ctx, id)
	if err != nil {
		return nil, err
	}
	name, provider, desc := cur.Name, cur.Provider, cur.Description
	hours, mandatory, validity, active := cur.DurationHours, cur.Mandatory, cur.ValidityMonths, cur.Active

	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			return nil, ErrBadInput
		}
		name = strings.TrimSpace(*in.Name)
	}
	if in.Provider != nil {
		provider = *in.Provider
	}
	if in.Description != nil {
		desc = *in.Description
	}
	if in.DurationHours != nil {
		if *in.DurationHours < 0 {
			return nil, ErrBadInput
		}
		hours = *in.DurationHours
	}
	if in.Mandatory != nil {
		mandatory = *in.Mandatory
	}
	if in.Present["validity_months"] {
		if in.ValidityMonths != nil && *in.ValidityMonths <= 0 {
			return nil, ErrBadInput
		}
		validity = in.ValidityMonths // nil clears it: "never expires"
	}
	if in.Active != nil {
		active = *in.Active
	}
	if in.Status != nil {
		switch strings.ToLower(strings.TrimSpace(*in.Status)) {
		case "active":
			active = true
		case "inactive":
			active = false
		default:
			return nil, ErrBadInput
		}
	}

	if _, err := s.pool.Exec(ctx, `
		UPDATE erp_training_courses SET name=$2, provider=$3, description=$4,
		       duration_hours=$5, mandatory=$6, validity_months=$7, active=$8, updated_at=NOW()
		WHERE id=$1`, id, name, provider, desc, hours, mandatory, validity, active); err != nil {
		return nil, err
	}
	return s.GetCourse(ctx, id)
}

// PatchRequisitionInput is the editable part of a job position.
type PatchRequisitionInput struct {
	Title           *string         `json:"title"`
	DepartmentCode  *string         `json:"department_code"`
	EmploymentType  *string         `json:"employment_type"`
	Headcount       *int            `json:"headcount"`
	HiringManagerNo *string         `json:"hiring_manager_employee_no"`
	Justification   *string         `json:"justification"`
	TargetStartDate *string         `json:"target_start_date"`
	SalaryMin       *float64        `json:"salary_min"`
	SalaryMax       *float64        `json:"salary_max"`
	SalaryCurrency  *string         `json:"salary_currency"`
	PostedOn        *string         `json:"posted_on"`
	Attrs           map[string]any  `json:"attrs"`
	Present         map[string]bool `json:"-"`
}

func parseOptionalDate(p *string) (*time.Time, error) {
	if p == nil || strings.TrimSpace(*p) == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(*p))
	if err != nil {
		return nil, ErrBadInput
	}
	return &t, nil
}

// UpdateRequisition edits a job position, only while it is still a draft.
// Once it has gone for approval or opened, people have acted on its salary and
// headcount, so changing it silently would rewrite what they approved.
func (s *Store) UpdateRequisition(ctx context.Context, id uuid.UUID, in PatchRequisitionInput) (*JobRequisition, error) {
	cur, err := s.GetRequisition(ctx, id)
	if err != nil {
		return nil, err
	}
	if cur.Status != "draft" {
		return nil, fmt.Errorf("%w: only a draft job position can be edited; this one is %s",
			ErrConflict, strings.ReplaceAll(cur.Status, "_", " "))
	}
	p := in.Present

	title := cur.Title
	if in.Title != nil {
		if strings.TrimSpace(*in.Title) == "" {
			return nil, ErrBadInput
		}
		title = strings.TrimSpace(*in.Title)
	}
	empType := cur.EmploymentType
	if in.EmploymentType != nil && strings.TrimSpace(*in.EmploymentType) != "" {
		v, ok := NormaliseEmploymentType(*in.EmploymentType)
		if !ok {
			return nil, ErrBadInput
		}
		empType = v
	}
	headcount := cur.Headcount
	if in.Headcount != nil {
		if *in.Headcount <= 0 {
			return nil, ErrBadInput
		}
		headcount = *in.Headcount
	}
	justification := cur.Justification
	if in.Justification != nil {
		justification = *in.Justification
	}
	target := cur.TargetStartDate
	if p["target_start_date"] {
		if target, err = parseOptionalDate(in.TargetStartDate); err != nil {
			return nil, err
		}
	}
	posted := cur.PostedOn
	if p["posted_on"] {
		if posted, err = parseOptionalDate(in.PostedOn); err != nil {
			return nil, err
		}
	}
	salMin, salMax := cur.SalaryMin, cur.SalaryMax
	if p["salary_min"] {
		salMin = in.SalaryMin
	}
	if p["salary_max"] {
		salMax = in.SalaryMax
	}
	if (salMin != nil && *salMin < 0) || (salMax != nil && *salMax < 0) ||
		(salMin != nil && salMax != nil && *salMax < *salMin) {
		return nil, ErrBadInput
	}
	currency := cur.SalaryCurrency
	if in.SalaryCurrency != nil && strings.TrimSpace(*in.SalaryCurrency) != "" {
		currency = strings.ToUpper(strings.TrimSpace(*in.SalaryCurrency))
	}
	attrs := cur.Attrs
	if attrs == nil {
		attrs = map[string]any{}
	}
	for k, v := range in.Attrs { // merge: keys not sent stay
		attrs[k] = v
	}
	attrsJSON, _ := json.Marshal(attrs)

	// Department and hiring manager are looked up by their codes. Absent keeps
	// the current one; sent blank clears it; sent but unknown is a bad input
	// rather than a silent clear.
	dept, manager := "", ""
	setDept, setMgr := p["department_code"], p["hiring_manager_employee_no"]
	if setDept && in.DepartmentCode != nil {
		dept = strings.ToUpper(strings.TrimSpace(*in.DepartmentCode))
	}
	if setMgr && in.HiringManagerNo != nil {
		manager = strings.TrimSpace(*in.HiringManagerNo)
	}
	if dept != "" {
		var n int
		if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM erp_departments WHERE code=$1`, dept).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, ErrBadInput
		}
	}
	if manager != "" {
		var n int
		if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM erp_employees WHERE employee_no=$1`, manager).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, ErrBadInput
		}
	}

	// status = 'draft' in the WHERE closes the window between the read above
	// and a concurrent move to approval.
	tag, err := s.pool.Exec(ctx, `
		UPDATE erp_job_requisitions SET
		  title=$2, employment_type=$3, headcount=$4, justification=$5,
		  target_start_date=$6, posted_on=$7, salary_min=$8, salary_max=$9,
		  salary_currency=$10, attrs=$11,
		  department_id = CASE WHEN $12 THEN (SELECT id FROM erp_departments WHERE code = NULLIF($13,'')) ELSE department_id END,
		  hiring_manager_id = CASE WHEN $14 THEN (SELECT id FROM erp_employees WHERE employee_no = NULLIF($15,'')) ELSE hiring_manager_id END,
		  updated_at=NOW()
		WHERE id=$1 AND status='draft'`,
		id, title, empType, headcount, justification, target, posted, salMin, salMax,
		currency, attrsJSON, setDept, dept, setMgr, manager)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, fmt.Errorf("%w: only a draft job position can be edited; it has just moved on", ErrConflict)
	}
	return s.GetRequisition(ctx, id)
}

// PatchCycleInput is the editable part of a performance cycle. The code is
// its identity and is not editable.
type PatchCycleInput struct {
	Name        *string         `json:"name"`
	PeriodStart *string         `json:"period_start"`
	PeriodEnd   *string         `json:"period_end"`
	Present     map[string]bool `json:"-"`
}

// UpdateReviewCycle edits a performance cycle, only while it is a draft. An
// open cycle already has reviews written against its period.
func (s *Store) UpdateReviewCycle(ctx context.Context, id uuid.UUID, in PatchCycleInput) (*ReviewCycle, error) {
	var status, name string
	var start, end time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT status, name, period_start, period_end FROM erp_review_cycles WHERE id=$1`, id).
		Scan(&status, &name, &start, &end); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if status != "draft" {
		return nil, fmt.Errorf("%w: only a draft performance cycle can be edited; this one is %s", ErrConflict, status)
	}
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			return nil, ErrBadInput
		}
		name = strings.TrimSpace(*in.Name)
	}
	if in.PeriodStart != nil {
		t, err := time.Parse("2006-01-02", strings.TrimSpace(*in.PeriodStart))
		if err != nil {
			return nil, ErrBadInput
		}
		start = t
	}
	if in.PeriodEnd != nil {
		t, err := time.Parse("2006-01-02", strings.TrimSpace(*in.PeriodEnd))
		if err != nil {
			return nil, ErrBadInput
		}
		end = t
	}
	if end.Before(start) {
		return nil, ErrBadInput
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE erp_review_cycles SET name=$2, period_start=$3, period_end=$4, updated_at=NOW()
		WHERE id=$1 AND status='draft'`, id, name, start, end)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, fmt.Errorf("%w: only a draft performance cycle can be edited; it has just moved on", ErrConflict)
	}
	cycles, err := s.ListReviewCycles(ctx, "")
	if err != nil {
		return nil, err
	}
	for i := range cycles {
		if cycles[i].ID == id {
			return &cycles[i], nil
		}
	}
	return nil, ErrNotFound
}
