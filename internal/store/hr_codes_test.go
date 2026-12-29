package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func employeeNumber(t *testing.T, no string) int {
	t.Helper()
	if !regexp.MustCompile(`^EMP \d{5}$`).MatchString(no) {
		t.Fatalf("employee number %q is not in the form EMP 00244", no)
	}
	var n int
	if _, err := fmt.Sscanf(no, "EMP %d", &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// numbered removes the people a test added without a number of its own.
func (f *fixture) numbered(t *testing.T) {
	t.Cleanup(func() {
		_, _ = f.store.pool.Exec(context.Background(), `DELETE FROM erp_employees WHERE last_name = $1`, f.prefix)
	})
}

func TestBlankEmployeeNumbersAreGivenOutOnceEach(t *testing.T) {
	f := newFixture(t)
	f.numbered(t)
	ctx := context.Background()

	first, err := f.store.CreateEmployee(ctx, CreateEmployeeInput{FirstName: "First", LastName: f.prefix})
	if err != nil {
		t.Fatal(err)
	}
	start := employeeNumber(t, first.EmployeeNo)

	const n = 12
	got := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			e, err := f.store.CreateEmployee(ctx, CreateEmployeeInput{FirstName: fmt.Sprintf("P%d", i), LastName: f.prefix})
			if errs[i] = err; err == nil {
				got[i] = e.EmployeeNo
			}
		})
	}
	wg.Wait()
	seen := map[int]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("person %d: %v", i, errs[i])
		}
		seen[employeeNumber(t, got[i])] = true
	}
	for i := 1; i <= n; i++ {
		if !seen[start+i] {
			t.Errorf("EMP %05d was not given out: %v", start+i, got)
		}
	}
}

func TestEmployeeNumberFollowsTheHighestInAnySpelling(t *testing.T) {
	f := newFixture(t)
	f.numbered(t)
	ctx := context.Background()
	first, err := f.store.CreateEmployee(ctx, CreateEmployeeInput{FirstName: "A", LastName: f.prefix})
	if err != nil {
		t.Fatal(err)
	}
	n := employeeNumber(t, first.EmployeeNo)
	// The form the HR app used to make, with a stray space around it.
	typed := fmt.Sprintf("EMP-%04d", n+5)
	dashed, err := f.store.CreateEmployee(ctx, CreateEmployeeInput{EmployeeNo: " " + typed + " ", FirstName: "B", LastName: f.prefix})
	if err != nil {
		t.Fatal(err)
	}
	if dashed.EmployeeNo != typed {
		t.Errorf("typed number stored as %q, want %q", dashed.EmployeeNo, typed)
	}
	next, err := f.store.CreateEmployee(ctx, CreateEmployeeInput{FirstName: "C", LastName: f.prefix})
	if err != nil {
		t.Fatal(err)
	}
	if got := employeeNumber(t, next.EmployeeNo); got != n+6 {
		t.Errorf("next number = %d, want %d", got, n+6)
	}

	_, err = f.store.CreateEmployee(ctx, CreateEmployeeInput{EmployeeNo: typed, FirstName: "D", LastName: f.prefix})
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), typed+" is already used") {
		t.Errorf("a number in use: err = %v, want a conflict naming it", err)
	}
}

func TestTheSamePersonSavedTwiceIsRefused(t *testing.T) {
	f := newFixture(t)
	f.numbered(t)
	ctx := context.Background()
	in := CreateEmployeeInput{FirstName: "Ann", LastName: f.prefix, HireDate: "2026-12-29"}
	first, err := f.store.CreateEmployee(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	in.FirstName = " ann "
	_, err = f.store.CreateEmployee(ctx, in)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), first.EmployeeNo) {
		t.Fatalf("second save: err = %v, want a conflict naming %s", err, first.EmployeeNo)
	}
	// Someone else of that name starting another day, and the same name later on.
	in.HireDate = "2027-01-04"
	if _, err := f.store.CreateEmployee(ctx, in); err != nil {
		t.Errorf("namesake with another hire date: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE erp_employees SET created_at = now() - interval '2 hours' WHERE last_name = $1`, f.prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CreateEmployee(ctx, in); err != nil {
		t.Errorf("namesake two hours later: %v", err)
	}
}

func TestImportDoesNotNumberRows(t *testing.T) {
	f := newFixture(t)
	f.numbered(t)
	out, err := f.store.ImportEmployees(context.Background(), []CreateEmployeeInput{
		{FirstName: "No", LastName: f.prefix},
		{EmployeeNo: f.employeeNo("1"), FirstName: "Has", LastName: f.prefix},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Imported != 1 || len(out.Failed) != 1 || out.Failed[0].Message != "employee number is required" {
		t.Errorf("import = %+v", out)
	}
}

func TestHiringTwiceAtOnceFilesOnePerson(t *testing.T) {
	f := newFixture(t)
	f.numbered(t)
	ctx := context.Background()
	s := f.store
	req, err := s.CreateRequisition(ctx, CreateRequisitionInput{Title: f.prefix})
	if err != nil {
		t.Fatal(err)
	}
	var cand, app uuid.UUID
	if err := s.pool.QueryRow(ctx, `INSERT INTO erp_candidates (full_name) VALUES ($1) RETURNING id`, f.prefix).Scan(&cand); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(ctx, `DELETE FROM erp_job_requisitions WHERE id = $1`, req.ID)
		_, _ = s.pool.Exec(ctx, `DELETE FROM erp_candidates WHERE id = $1`, cand)
	})
	if err := s.pool.QueryRow(ctx, `INSERT INTO erp_applications (requisition_id, candidate_id, stage) VALUES ($1, $2, 'offer') RETURNING id`,
		req.ID, cand).Scan(&app); err != nil {
		t.Fatal(err)
	}

	// Refused halfway: nobody is filed and the application stays at offer.
	if _, _, err := s.HireApplicant(ctx, app, CreateEmployeeInput{FirstName: "X", LastName: f.prefix, DepartmentCode: "NO-SUCH"}, ""); err == nil {
		t.Fatal("hired into a department that does not exist")
	}

	// Different spellings, so only the lock on the application can stop the second.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() {
			_, _, errs[i] = s.HireApplicant(ctx, app, CreateEmployeeInput{FirstName: fmt.Sprintf("Hire%d", i), LastName: f.prefix}, "")
		})
	}
	wg.Wait()
	hired := 0
	for _, err := range errs {
		if err == nil {
			hired++
		} else if !errors.Is(err, ErrConflict) {
			t.Errorf("second hire: %v, want a conflict", err)
		}
	}
	var people int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM erp_employees WHERE last_name = $1`, f.prefix).Scan(&people); err != nil {
		t.Fatal(err)
	}
	if hired != 1 || people != 1 {
		t.Errorf("hired %d times, %d people filed; want 1 and 1", hired, people)
	}
}

func TestDepartmentCodeComesFromItsName(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := strings.ToUpper(f.prefix)
	t.Cleanup(func() {
		_, _ = f.store.pool.Exec(ctx, `DELETE FROM erp_departments WHERE code LIKE $1`, strings.Trim(notCodeChars.ReplaceAllString(p, "-"), "-")+"%")
	})
	made, err := f.store.CreateDepartment(ctx, CreateDepartmentInput{Name: f.prefix + " Site / ops"})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Trim(notCodeChars.ReplaceAllString(p, "-"), "-") + "-SITE-OPS"
	if len(want) <= maxDepartmentCode && made.Code != want {
		t.Errorf("code = %q, want %q", made.Code, want)
	}
	if _, err := f.store.CreateDepartment(ctx, CreateDepartmentInput{Name: f.prefix + " SITE / OPS "}); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), made.Code) {
		t.Errorf("same name again: err = %v, want a conflict naming %s", err, made.Code)
	}
	other, err := f.store.CreateDepartment(ctx, CreateDepartmentInput{Name: f.prefix + " Site-ops"})
	if err != nil {
		t.Fatal(err)
	}
	if other.Code != made.Code+"-2" {
		t.Errorf("a different name with the same code = %q, want %q", other.Code, made.Code+"-2")
	}
	if _, err := f.store.CreateDepartment(ctx, CreateDepartmentInput{Code: made.Code, Name: "Typed"}); !errors.Is(err, ErrConflict) {
		t.Errorf("a typed code in use: err = %v, want a conflict", err)
	}
}
