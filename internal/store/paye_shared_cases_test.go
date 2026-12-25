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

// Unpaid-leave cases: IAG uses the fixed 30-day method (decision 2026-12-22),
// the same figures Finance's engine and the HR app compute from the same table.
// Unpaid days are calendar days here, as on Finance's sheet (days worked = 30 -
// days absent).
type unpaidSharedCase struct {
	Name          string  `json:"name"`
	Period        string  `json:"period"`
	MonthlyBasic  float64 `json:"monthly_basic"`
	UnpaidDays    float64 `json:"unpaid_days"`
	AdjustedBasic int64   `json:"adjusted_basic"`
	PAYE          int64   `json:"paye_whole"`
	NSSFEmployee  int64   `json:"nssf_employee_whole"`
	NSSFEmployer  int64   `json:"nssf_employer_whole"`
}

func TestSharedUnpaidLeaveCases(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	raw, err := os.ReadFile("testdata/paye_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []unpaidSharedCase `json:"unpaid_leave_cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Cases) == 0 {
		t.Fatal("no unpaid-leave cases loaded")
	}
	for _, c := range doc.Cases {
		c := c
		t.Run(c.Name, func(t *testing.T) {
			on, err := time.Parse("2006-01-02", c.Period+"-15")
			if err != nil {
				t.Fatal(err)
			}
			bands, err := s.LoadTaxBands(ctx, PayrollScheme, on)
			if err != nil {
				t.Fatal(err)
			}
			rates, err := s.LoadStatutoryRates(ctx, on)
			if err != nil {
				t.Fatal(err)
			}
			// 22 working days is deliberately not 30: under fixed_30 it must not matter.
			slip := ComputePayslip(PayslipInput{
				MonthlyBasic: c.MonthlyBasic, WorkingDays: 22, UnpaidLeaveDays: 99,
				ProRata: ProRataFixed30, CalendarDays: 31, UnpaidCalendar: c.UnpaidDays,
				Bands: bands, Statutory: rates,
			})
			for what, p := range map[string][2]float64{
				"adjusted basic": {slip.EarnedBasic, float64(c.AdjustedBasic)},
				"PAYE":           {slip.PAYE, float64(c.PAYE)},
				"NSSF employee":  {slip.NSSFEmployee, float64(c.NSSFEmployee)},
				"NSSF employer":  {slip.NSSFEmployer, float64(c.NSSFEmployer)},
			} {
				if p[0] != p[1] {
					t.Errorf("%s = %.2f, want %.0f", what, p[0], p[1])
				}
			}
		})
	}
}

// Table cases: the PAYE table chosen by the person running payroll, forced
// against what the pay date would pick. Resident only, like the cases above.
type taxTableCase struct {
	Name          string `json:"name"`
	Period        string `json:"period"`
	TaxTable      string `json:"tax_table"`
	Resident      bool   `json:"resident"`
	MonthlyIncome int64  `json:"monthly_income"`
	PAYE          int64  `json:"paye_whole"`
}

func TestSharedTaxTableCases(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	raw, err := os.ReadFile("testdata/paye_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []taxTableCase `json:"table_cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Cases) == 0 {
		t.Fatal("no table cases loaded")
	}
	ran := 0
	for _, c := range doc.Cases {
		if !c.Resident {
			continue // the HR service has one resident scale per table
		}
		c := c
		t.Run(c.Name, func(t *testing.T) {
			bands, err := s.LoadTaxBandsForTable(ctx, PayrollScheme, c.TaxTable)
			if err != nil {
				t.Fatalf("load table %s: %v", c.TaxTable, err)
			}
			if got, want := ComputePAYE(float64(c.MonthlyIncome), bands), float64(c.PAYE); got != want {
				t.Errorf("PAYE = %.0f, want %.0f", got, want)
			}
		})
		ran++
	}
	if ran == 0 {
		t.Fatal("every case was skipped")
	}
}
