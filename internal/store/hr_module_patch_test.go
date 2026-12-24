package store

import (
	"context"
	"testing"
)

// A PATCH keeps the fields it does not name. It used to replace the whole
// document: a grievance saved with only its status and resolution lost the
// employee and the complaint, and a site set inactive lost its fence.
func TestHRModulePatchKeepsUnnamedFields(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	made, err := s.CreateHRModuleRecord(ctx, "sites", UpsertHRModuleInput{
		Status: "Active",
		Data: map[string]any{
			"name": "Patch Test Site", "code": "PTS-1", "latitude": "0.3476",
			"longitude": "32.5825", "radiusMeters": "150", "status": "Active",
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = s.DeleteHRModuleRecord(ctx, "sites", made.ID) })

	got, err := s.UpdateHRModuleRecord(ctx, "sites", made.ID, UpsertHRModuleInput{
		Status: "Inactive",
		Data:   map[string]any{"status": "Inactive", "radiusMeters": "200"},
	})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if got.Status != "Inactive" {
		t.Fatalf("status = %q, want Inactive", got.Status)
	}
	want := map[string]string{
		"name": "Patch Test Site", "code": "PTS-1", "latitude": "0.3476",
		"longitude": "32.5825", "radiusMeters": "200", "status": "Inactive",
	}
	for k, v := range want {
		if got.Data[k] != v {
			t.Errorf("data[%s] = %v, want %q", k, got.Data[k], v)
		}
	}
}
