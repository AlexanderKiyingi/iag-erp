package store

import "testing"

// Mbarara is its own plant; the seed and the filter both called it Mbale.
func TestMbararaIsItsOwnPlant(t *testing.T) {
	for in, want := range map[string]string{
		"Mbarara Processing Unit": "mbarara", "mbarara": "mbarara", "mbale": "mbale",
	} {
		if got := ResolvePlantFilter(in); got != want {
			t.Errorf("ResolvePlantFilter(%q) = %q, want %q", in, got, want)
		}
	}
	s := testStore(t)
	sites, err := s.ListWorksites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range sites {
		if w.Code == "MBARARA" && w.PlantCode != "mbarara" {
			t.Errorf("worksite MBARARA has plant %q", w.PlantCode)
		}
	}
}
