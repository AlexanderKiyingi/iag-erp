package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Employee numbers and department codes, made here when the caller leaves them
// blank. The HR app used to make them in the browser from the rows it had
// loaded, so two people adding staff at once were given the same number.

// errEmployeeNoTaken is a conflict: writeStoreError answers 409 with the reason.
var errEmployeeNoTaken = fmt.Errorf("%w", ErrConflict)

// violates reports whether err is a unique violation of that constraint.
func violates(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}

// repeatWindow is how long after a person is added that the same name and hire
// date is read as the same save sent again (a slow answer, a second click).
const repeatWindow = "1 hour"

// nextEmployeeNo gives the number after the highest one in use, in the form the
// roster uses: EMP 00244. EMP-0244 and EMP244 count towards the highest too.
//
// The lock is held until the caller's transaction ends, so numbers are given
// out one at a time.
func nextEmployeeNo(ctx context.Context, tx pgx.Tx, in CreateEmployeeInput, hireDate *time.Time) (string, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('erp_employees.employee_no'))`); err != nil {
		return "", err
	}
	// A typed number stopped the same person being filed twice. Without one,
	// this does.
	var existing string
	err := tx.QueryRow(ctx, `
		SELECT employee_no FROM erp_employees
		WHERE lower(btrim(first_name)) = lower(btrim($1)) AND lower(btrim(last_name)) = lower(btrim($2))
		  AND hire_date IS NOT DISTINCT FROM $3::date
		  AND created_at > now() - $4::interval
		ORDER BY created_at DESC LIMIT 1`, in.FirstName, in.LastName, hireDate, repeatWindow).Scan(&existing)
	if err == nil {
		return "", refuse("%s %s was just added as %s. Open that record instead of adding them again",
			strings.TrimSpace(in.FirstName), strings.TrimSpace(in.LastName), existing)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var last int
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(substring(employee_no FROM '^[Ee][Mm][Pp][ -]*([0-9]{1,8})$')::int), 0)
		FROM erp_employees`).Scan(&last)
	return fmt.Sprintf("EMP %05d", last+1), err
}

var notCodeChars = regexp.MustCompile(`[^A-Z0-9]+`)

// maxDepartmentCode is the length the HR app has always cut a code to.
const maxDepartmentCode = 32

// departmentCodeFromName makes a code out of the department's name, the way the
// existing ones read: "Site Ops" is SITE-OPS. A code another department holds
// gets a number after it. The same name at the same plant is refused: that is
// the same department.
func departmentCodeFromName(ctx context.Context, tx pgx.Tx, name, plant string) (string, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('erp_departments.code'))`); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	var existing string
	var active bool
	err := tx.QueryRow(ctx, `
		SELECT code, active FROM erp_departments
		WHERE lower(btrim(name)) = lower($1) AND COALESCE(plant_code, '') = $2
		ORDER BY active DESC, code LIMIT 1`, name, plant).Scan(&existing, &active)
	switch {
	case err == nil && active:
		return "", refuse("there is already a department called %s (%s)", name, existing)
	case err == nil:
		return "", refuse("there is already a department called %s (%s), but it is switched off. Make it active again instead", name, existing)
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}
	base := strings.Trim(notCodeChars.ReplaceAllString(strings.ToUpper(name), "-"), "-")
	if len(base) > maxDepartmentCode {
		base = strings.TrimRight(base[:maxDepartmentCode], "-")
	}
	if base == "" {
		base = "DEPT"
	}
	for n := 1; ; n++ {
		code := base
		if n > 1 {
			code = fmt.Sprintf("%s-%d", base, n)
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_departments WHERE code = $1)`, code).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return code, nil
		}
	}
}
