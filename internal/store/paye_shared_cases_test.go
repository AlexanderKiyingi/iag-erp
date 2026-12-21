package store

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// Shared PAYE/NSSF cases.
//
// testdata/paye_cases.json is one of three byte-identical copies: iag-hr
// (src/lib/__fixtures__/paye_cases.json), iag-finance
// (internal/payroll/testdata/paye_cases.json) and this repo. The HR service,
// the HR app's browser engine and the Finance engine each compute Uganda
// payroll on their own; this table keeps them agreeing. All three copies, and
// the three tests that read them, must change together.
//
// Payroll is in whole Uganda shillings (decision 2026-12-22), so this engine is
// checked against the `*_whole` figures, which are exact, using the bands and rates the migrations seed (010 for the
// 2023 scale, 036 for the 2026 scale). It needs TEST_DATABASE_URL, like the
// rest of the database-backed tests.
//
// Non-resident cases are skipped: the HR service has one resident scale and no
// resident/non-resident split. Non-residents are not paid through HR payroll.

type payeSharedCase struct {
	Name          string `json:"name"`
	Period        string `json:"period"`
	Resident      bool   `json:"resident"`
	MonthlyIncome int64  `json:"monthly_income"`
	PAYE          int64  `json:"paye_whole"`
	NSSFEmployee  int64  `json:"nssf_employee_whole"`
	NSSFEmployer  int64  `json:"nssf_employer_whole"`
}

func TestSharedPayeCases(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	raw, err := os.ReadFile("testdata/paye_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []payeSharedCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Cases) == 0 {
		t.Fatal("no cases loaded")
	}

	ran := 0
	for _, c := range doc.Cases {
		if !c.Resident {
			continue // no resident/non-resident split in HR; see the note above
		}
		c := c
		t.Run(c.Name, func(t *testing.T) {
			on, err := time.Parse("2006-01-02", c.Period+"-15")
			if err != nil {
				t.Fatal(err)
			}
			bands, err := s.LoadTaxBands(ctx, PayrollScheme, on)
			if err != nil {
				t.Fatalf("load bands: %v", err)
			}
			income := float64(c.MonthlyIncome)
			if got, want := ComputePAYE(income, bands), float64(c.PAYE); got != want {
				t.Errorf("PAYE = %.0f, want %.0f", got, want)
			}

			rates, err := s.LoadStatutoryRates(ctx, on)
			if err != nil {
				t.Fatalf("load statutory rates: %v", err)
			}
			var nssf *StatutoryRate
			for i := range rates {
				if rates[i].Code == "NSSF" {
					nssf = &rates[i]
				}
			}
			if nssf == nil {
				t.Fatal("no NSSF rate in force")
			}
			ee, er := nssf.ContributionOn(income)
			if want := float64(c.NSSFEmployee); ee != want {
				t.Errorf("NSSF employee = %.0f, want %.0f", ee, want)
			}
			if want := float64(c.NSSFEmployer); er != want {
				t.Errorf("NSSF employer = %.0f, want %.0f", er, want)
			}
		})
		ran++
	}
	if ran == 0 {
		t.Fatal("every case was skipped")
	}
}
