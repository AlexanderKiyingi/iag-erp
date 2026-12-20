package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const employeeColumns = `e.id, e.employee_no, e.first_name, e.last_name, e.email, e.phone,
	e.department_id, d.code, d.name, e.job_title, e.employment_type, e.status,
	e.hire_date, e.birth_date, e.plant_code, e.operator_ref, e.user_id, e.manager_id, m.employee_no,
	e.attrs, e.created_at, e.updated_at`

const employeeFrom = `FROM erp_employees e
	LEFT JOIN erp_departments d ON d.id = e.department_id
	LEFT JOIN erp_employees m ON m.id = e.manager_id`

func (s *Store) GetDepartment(ctx context.Context, code string) (*Department, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	var d Department
	var attrs []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, code, name, plant_code, active, attrs, created_at
		FROM erp_departments WHERE code = $1`, code).Scan(
		&d.ID, &d.Code, &d.Name, &d.PlantCode, &d.Active, &attrs, &d.CreatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}
	d.Attrs = scanAttrs(attrs)
	return &d, nil
}

func (s *Store) GetEmployeeByUserID(ctx context.Context, userID uuid.UUID) (*Employee, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT `+employeeColumns+` `+employeeFrom+` WHERE e.user_id = $1`, userID)
	return scanEmployeeRow(row)
}

func (s *Store) ListDirectReports(ctx context.Context, employeeNo string) ([]Employee, error) {
	employeeNo = strings.TrimSpace(employeeNo)
	if employeeNo == "" {
		return nil, ErrBadInput
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+employeeColumns+` `+employeeFrom+`
		WHERE e.manager_id = (SELECT id FROM erp_employees WHERE employee_no = $1)
		ORDER BY e.last_name, e.first_name`, employeeNo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEmployees(rows)
}

func (s *Store) getLeaveRequestByID(ctx context.Context, id uuid.UUID) (*LeaveRequest, error) {
	return scanLeaveRequest(s.pool.QueryRow(ctx,
		`SELECT `+leaveRequestColumns+` `+leaveRequestFrom+` WHERE lr.id = $1`, id))
}

// leaveRequestColumns and scanLeaveRequest are shared with ListLeaveRequests.
// The department join is LEFT: an inner join used to hide the leave of every
// employee who had not been assigned a department, in the list and in the
// approval queue alike.
const leaveRequestColumns = `lr.id, lr.employee_id, e.employee_no, e.first_name || ' ' || e.last_name,
	lr.leave_type_id, lt.code, lt.name, lr.starts_on, lr.ends_on, lr.days,
	lr.reason, lr.status, lr.approver_ref, lr.decision_note, lr.decided_at,
	lr.chain_stage, lr.created_at`

const leaveRequestFrom = `FROM erp_leave_requests lr
	JOIN erp_employees e ON e.id = lr.employee_id
	LEFT JOIN erp_departments d ON d.id = e.department_id
	JOIN erp_leave_types lt ON lt.id = lr.leave_type_id`

func scanLeaveRequest(row pgx.Row) (*LeaveRequest, error) {
	var lr LeaveRequest
	err := row.Scan(&lr.ID, &lr.EmployeeID, &lr.EmployeeNo, &lr.EmployeeName,
		&lr.LeaveTypeID, &lr.LeaveTypeCode, &lr.LeaveTypeName, &lr.StartsOn, &lr.EndsOn,
		&lr.Days, &lr.Reason, &lr.Status, &lr.ApproverRef, &lr.DecisionNote,
		&lr.DecidedAt, &lr.ChainStage, &lr.CreatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &lr, nil
}

func (s *Store) GetLeaveRequest(ctx context.Context, id uuid.UUID) (*LeaveRequest, error) {
	return s.getLeaveRequestByID(ctx, id)
}

func (s *Store) GetEmployeeByOperatorRef(ctx context.Context, operatorRef string) (*Employee, error) {
	operatorRef = strings.TrimSpace(operatorRef)
	if operatorRef == "" {
		return nil, ErrBadInput
	}
	row := s.pool.QueryRow(ctx, `
		SELECT `+employeeColumns+` `+employeeFrom+` WHERE e.operator_ref = $1`, operatorRef)
	return scanEmployeeRow(row)
}

// OperatorRosterRow is what iag-production needs of an employee to keep its
// operator registry in step with HR: no contact details, no dates, no pay.
type OperatorRosterRow struct {
	EmployeeNo  string `json:"employee_no"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	JobTitle    string `json:"job_title"`
	Status      string `json:"status"`
	PlantCode   string `json:"plant_code"`
	OperatorRef string `json:"operator_ref"`
}

// ListOperatorRoster returns every employee with a production operator ref
// — active or not, so a consumer can deactivate the ones who have left.
// Paged by employee_no for a stable walk.
func (s *Store) ListOperatorRoster(ctx context.Context, plantCode string, limit, offset int) ([]OperatorRosterRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	q := `SELECT e.employee_no, e.first_name, e.last_name, e.job_title, e.status,
	             COALESCE(e.plant_code, ''), e.operator_ref
	      FROM erp_employees e
	      WHERE e.operator_ref IS NOT NULL AND e.operator_ref <> ''`
	args := []any{}
	if plantCode = strings.TrimSpace(plantCode); plantCode != "" {
		args = append(args, plantCode)
		q += ` AND e.plant_code = $1`
	}
	args = append(args, limit, offset)
	q += ` ORDER BY e.employee_no LIMIT $` + itoa(len(args)-1) + ` OFFSET $` + itoa(len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OperatorRosterRow{}
	for rows.Next() {
		var r OperatorRosterRow
		if err := rows.Scan(&r.EmployeeNo, &r.FirstName, &r.LastName, &r.JobTitle, &r.Status, &r.PlantCode, &r.OperatorRef); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DepartmentRosterRow is one person on a department roster: what another
// service needs to offer HR's people in a picker, and no personal fields.
type DepartmentRosterRow struct {
	EmployeeNo     string `json:"employee_no"`
	FirstName      string `json:"first_name"`
	LastName       string `json:"last_name"`
	JobTitle       string `json:"job_title"`
	Status         string `json:"status"`
	EmploymentType string `json:"employment_type"`
	DepartmentCode string `json:"department_code"`
	PlantCode      string `json:"plant_code"`
	UserID         string `json:"user_id,omitempty"`
}

// ListDepartmentRoster returns the employees and consultants in the given
// departments (codes from erp_departments), active or not, so a consumer can
// deactivate people who left or moved. HR is the only place people are
// enrolled; other services select from this list. Paged by employee_no.
func (s *Store) ListDepartmentRoster(ctx context.Context, departments []string, plantCode string, limit, offset int) ([]DepartmentRosterRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	codes := make([]string, 0, len(departments))
	for _, d := range departments {
		if d = strings.ToUpper(strings.TrimSpace(d)); d != "" {
			codes = append(codes, d)
		}
	}
	if len(codes) == 0 {
		return nil, fmt.Errorf("%w: department is required, e.g. ?department=MAINT", ErrBadInput)
	}
	q := `SELECT e.employee_no, e.first_name, e.last_name, COALESCE(e.job_title, ''), e.status,
	             e.employment_type, d.code, COALESCE(e.plant_code, ''), COALESCE(e.user_id::text, '')
	      FROM erp_employees e
	      JOIN erp_departments d ON d.id = e.department_id
	      WHERE upper(d.code) = ANY($1)`
	args := []any{codes}
	if plantCode = strings.TrimSpace(plantCode); plantCode != "" {
		args = append(args, plantCode)
		q += ` AND e.plant_code = $2`
	}
	args = append(args, limit, offset)
	q += ` ORDER BY e.employee_no LIMIT $` + itoa(len(args)-1) + ` OFFSET $` + itoa(len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanRosterRows(rows)
}

// SearchPeopleDirectory finds working people (active, probation or on leave)
// in any department, for another service's "pick someone from HR" box:
// maintenance claiming an employee as a technician is the first. Same fields
// as the department roster, so nothing personal or about pay leaves HR.
//
// employeeNo, when set, is an exact lookup (case ignored) and q is ignored.
// Otherwise q matches name, employee number, job title or department code;
// an empty q returns the first people by name.
func (s *Store) SearchPeopleDirectory(ctx context.Context, q, employeeNo string, limit int) ([]DepartmentRosterRow, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	sql := `SELECT e.employee_no, e.first_name, e.last_name, COALESCE(e.job_title, ''), e.status,
	               e.employment_type, COALESCE(d.code, ''), COALESCE(e.plant_code, ''), COALESCE(e.user_id::text, '')
	        FROM erp_employees e
	        LEFT JOIN erp_departments d ON d.id = e.department_id
	        WHERE lower(e.status) IN ('active', 'probation', 'on_leave')`
	args := []any{}
	if no := strings.TrimSpace(employeeNo); no != "" {
		args = append(args, no)
		sql += ` AND lower(e.employee_no) = lower($1)`
	} else if q = strings.TrimSpace(q); q != "" {
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(q)+"%")
		sql += ` AND (e.first_name || ' ' || e.last_name ILIKE $1 OR e.employee_no ILIKE $1
		              OR COALESCE(e.job_title, '') ILIKE $1 OR COALESCE(d.code, '') ILIKE $1)`
	}
	args = append(args, limit)
	sql += ` ORDER BY e.first_name, e.last_name, e.employee_no LIMIT $` + itoa(len(args))
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return scanRosterRows(rows)
}

// scanRosterRows reads the column list the department roster and the people
// directory share.
func scanRosterRows(rows pgx.Rows) ([]DepartmentRosterRow, error) {
	defer rows.Close()
	out := []DepartmentRosterRow{}
	for rows.Next() {
		var r DepartmentRosterRow
		if err := rows.Scan(&r.EmployeeNo, &r.FirstName, &r.LastName, &r.JobTitle, &r.Status,
			&r.EmploymentType, &r.DepartmentCode, &r.PlantCode, &r.UserID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UnlinkedEmployeeNoByEmail finds the one working person with this email whose
// record has no login on it yet. Two people sharing an address match nobody.
func (s *Store) UnlinkedEmployeeNoByEmail(ctx context.Context, email string) (string, error) {
	var no string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(MIN(e.employee_no), '') FROM erp_employees e
		WHERE LOWER(TRIM(e.email)) = LOWER(TRIM($1)) AND e.user_id IS NULL AND `+workingStaff+`
		HAVING COUNT(*) = 1`, email).Scan(&no)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return no, err
}
