package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestUpdateCourseMergesAndSwitchesOff(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	code := "EG" + strings.ToUpper(uuid.NewString()[:6])
	months := 12
	made, err := s.CreateCourse(ctx, UpsertCourseInput{Code: code, Name: "First aid", Provider: "Red Cross",
		DurationHours: 8, Mandatory: true, ValidityMonths: &months})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(ctx, `DELETE FROM erp_training_courses WHERE id=$1`, made.ID) })

	name := "First aid (refresher)"
	got, err := s.UpdateCourse(ctx, made.ID, PatchCourseInput{Name: &name, Present: map[string]bool{"name": true}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != name || got.Provider != "Red Cross" || got.DurationHours != 8 || !got.Mandatory ||
		got.ValidityMonths == nil || *got.ValidityMonths != 12 || !got.Active || got.Code != code {
		t.Fatalf("unnamed fields changed: %+v", got)
	}

	off := "Inactive"
	got, err = s.UpdateCourse(ctx, made.ID, PatchCourseInput{Status: &off, Present: map[string]bool{"status": true}})
	if err != nil || got.Active {
		t.Fatalf("switch off: %v %+v", err, got)
	}
	if got.Name != name {
		t.Fatalf("name lost on status patch: %q", got.Name)
	}
	// Hidden from the default list, present when asked for.
	list, _ := s.ListCourses(ctx, false, false)
	for _, c := range list {
		if c.ID == made.ID {
			t.Fatal("inactive course in default list")
		}
	}
	list, _ = s.ListCourses(ctx, false, true)
	found := false
	for _, c := range list {
		found = found || c.ID == made.ID
	}
	if !found {
		t.Fatal("inactive course missing with include_inactive")
	}
	// Clearing validity needs the key present with a null.
	got, err = s.UpdateCourse(ctx, made.ID, PatchCourseInput{Present: map[string]bool{"validity_months": true}})
	if err != nil || got.ValidityMonths != nil {
		t.Fatalf("clear validity: %v %+v", err, got)
	}
	bad := "Paused"
	if _, err := s.UpdateCourse(ctx, made.ID, PatchCourseInput{Status: &bad}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad status: %v", err)
	}
	if _, err := s.UpdateCourse(ctx, uuid.New(), PatchCourseInput{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestUpdateRequisitionOnlyWhileDraft(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	min, max := 1000000.0, 2000000.0
	made, err := s.CreateRequisition(ctx, CreateRequisitionInput{Title: "Driver", Headcount: 2,
		Justification: "growth", SalaryMin: &min, SalaryMax: &max, Attrs: map[string]any{"a": "1", "b": "2"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(ctx, `DELETE FROM erp_job_requisitions WHERE id=$1`, made.ID) })

	title := "Senior driver"
	got, err := s.UpdateRequisition(ctx, made.ID, PatchRequisitionInput{Title: &title,
		Attrs: map[string]any{"b": "3"}, Present: map[string]bool{"title": true, "attrs": true}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != title || got.Headcount != 2 || got.Justification != "growth" ||
		got.SalaryMin == nil || *got.SalaryMin != min || got.SalaryMax == nil || *got.SalaryMax != max ||
		got.Attrs["a"] != "1" || got.Attrs["b"] != "3" {
		t.Fatalf("merge failed: %+v", got)
	}
	// Salary band can be cleared by naming it.
	got, err = s.UpdateRequisition(ctx, made.ID, PatchRequisitionInput{Present: map[string]bool{"salary_min": true}})
	if err != nil || got.SalaryMin != nil || got.SalaryMax == nil {
		t.Fatalf("clear min: %v %+v", err, got)
	}
	unknown := "NOPE-DEPT"
	if _, err := s.UpdateRequisition(ctx, made.ID, PatchRequisitionInput{DepartmentCode: &unknown,
		Present: map[string]bool{"department_code": true}}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("unknown dept: %v", err)
	}

	if _, err := s.SetRequisitionStatus(ctx, made.ID, "cancelled", ""); err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateRequisition(ctx, made.ID, PatchRequisitionInput{Title: &title})
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "only a draft job position") {
		t.Fatalf("non-draft: %v", err)
	}
}

func TestUpdateReviewCycleOnlyWhileDraft(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	code := "EG" + strings.ToUpper(uuid.NewString()[:6])
	made, err := s.CreateReviewCycle(ctx, CreateCycleInput{Code: code, Name: "FY27", PeriodStart: "2027-01-01", PeriodEnd: "2027-12-31"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.pool.Exec(ctx, `DELETE FROM erp_review_cycles WHERE id=$1`, made.ID) })

	name := "FY2027"
	got, err := s.UpdateReviewCycle(ctx, made.ID, PatchCycleInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != name || got.PeriodStart.Format("2006-01-02") != "2027-01-01" || got.PeriodEnd.Format("2006-01-02") != "2027-12-31" || got.Code != code {
		t.Fatalf("merge failed: %+v", got)
	}
	early := "2026-06-01"
	if _, err := s.UpdateReviewCycle(ctx, made.ID, PatchCycleInput{PeriodEnd: &early}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("end before start: %v", err)
	}
	if _, err := s.SetReviewCycleStatus(ctx, made.ID, "open"); err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateReviewCycle(ctx, made.ID, PatchCycleInput{Name: &name})
	if !errors.Is(err, ErrConflict) || !strings.Contains(fmt.Sprint(err), "only a draft performance cycle") {
		t.Fatalf("non-draft: %v", err)
	}
}
