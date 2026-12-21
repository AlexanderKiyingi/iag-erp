package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

// Payroll arithmetic.
//
// Kept apart from the persistence in payroll.go so the part that has to be
// right can be read, and tested, without a database. Every rate this file
// applies is passed in from erp_tax_bands and erp_statutory_rates: there is no
// percentage written down here.

// TaxBand is one band of a progressive scale.
type TaxBand struct {
	Seq        int      `json:"seq"`
	LowerBound float64  `json:"lower_bound"`
	UpperBound *float64 `json:"upper_bound,omitempty"`
	Rate       float64  `json:"rate"`
	BaseTax    float64  `json:"base_tax"`
}

// StatutoryRate is a flat contribution split between employee and employer.
type StatutoryRate struct {
	Code         string   `json:"code"`
	Name         string   `json:"name"`
	EmployeeRate float64  `json:"employee_rate"`
	EmployerRate float64  `json:"employer_rate"`
	MonthlyCap   *float64 `json:"monthly_cap,omitempty"`
}

// The ways to pro-rate basic pay for unpaid leave, a company setting
// (hr-settings payroll_pro_rata) as in SAP, Oracle, Workday and Dynamics.
const (
	// ProRataFixed30: daily rate = basic ÷ 30 in every month, whole shillings;
	// earned = daily rate × (30 − unpaid days), whole shillings. The default:
	// it is Finance's payroll sheet and the HR app, figure for figure.
	ProRataFixed30 = "fixed_30"
	// ProRataWorkingDays: basic × (working days − unpaid working days) ÷ working
	// days, rounded once. What this service did before the setting existed.
	ProRataWorkingDays = "working_days"
	// ProRataCalendarDays: as fixed_30 but the divisor is the days in the month.
	ProRataCalendarDays = "calendar_days"
)

// ValidProRata reports whether m is a method; empty means the default.
func ValidProRata(m string) bool {
	switch m {
	case "", ProRataFixed30, ProRataWorkingDays, ProRataCalendarDays:
		return true
	}
	return false
}

// earnedBasic is basic pay after unpaid leave under a pro-rata method.
//
// fixed_30 and calendar_days follow Finance and the HR app exactly, including
// their rounding order: the daily rate is rounded to a whole shilling first,
// then multiplied by the days worked and rounded again. A month with no unpaid
// leave pays the contracted basic itself, not round(basic ÷ 30) × 30 (decision
// 2026-12-22). Days worked never exceed the days in the period and never go
// below zero.
func earnedBasic(in PayslipInput) float64 {
	switch in.ProRata {
	case ProRataWorkingDays:
		if in.WorkingDays > 0 && in.UnpaidLeaveDays > 0 {
			unpaid := math.Min(in.UnpaidLeaveDays, in.WorkingDays)
			return roundShillings(in.MonthlyBasic * (in.WorkingDays - unpaid) / in.WorkingDays)
		}
		return roundShillings(in.MonthlyBasic)
	default:
		period := 30.0
		if in.ProRata == ProRataCalendarDays && in.CalendarDays > 0 {
			period = in.CalendarDays
		}
		worked := math.Max(0, math.Min(period, period-math.Max(0, in.UnpaidCalendar)))
		if worked >= period {
			// A full period pays the contracted basic itself (decision 2026-12-22).
			return roundShillings(math.Max(0, in.MonthlyBasic))
		}
		daily := roundShillings(math.Max(0, in.MonthlyBasic) / period)
		return roundShillings(daily * worked)
	}
}

// round2 rounds to the cent. Payroll no longer uses it (see roundShillings);
// it stays for the day counts in leave, which are not money.
func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// roundShillings rounds a payroll figure to whole Uganda shillings, half away
// from zero (half up for the non-negative amounts payroll works in). This is the
// mode Finance (decimal Round(0)) and the HR app (Math.round) use, so the three
// engines agree to the shilling. UGX has no minor unit in ISO 4217, and URA
// PAYE returns and NSSF schedules are in whole shillings.
//
// Figures are computed exactly and rounded once, at the point they become a
// payslip figure: PAYE, each contribution, earned basic, and so on. Net is
// gross less the already-whole deductions, so it is whole without a rounding of
// its own and the payslip foots.
func roundShillings(v float64) float64 {
	return math.Round(v)
}

// ComputePAYE applies a progressive scale to chargeable income.
//
// The bands must be ordered by lower bound; the caller reads them that way. An
// income below the first band's lower bound is untaxed rather than an error:
// somebody earning less than the threshold is the ordinary case, not a bad one.
func ComputePAYE(chargeable float64, bands []TaxBand) float64 {
	if chargeable <= 0 || len(bands) == 0 {
		return 0
	}
	var tax float64
	for _, b := range bands {
		if chargeable <= b.LowerBound {
			break
		}
		// The applicable band is the last one the income reaches into.
		if b.UpperBound == nil || chargeable <= *b.UpperBound {
			tax = b.BaseTax + b.Rate*(chargeable-b.LowerBound)
			break
		}
		// Income runs past this band; keep going. The cumulative base of the
		// next band already contains everything charged below it.
		tax = b.BaseTax + b.Rate*(*b.UpperBound-b.LowerBound)
	}
	if tax < 0 {
		return 0
	}
	return roundShillings(tax)
}

// ContributionOn returns the employee and employer shares of a statutory
// contribution on pensionable pay.
func (r StatutoryRate) ContributionOn(pensionable float64) (employee, employer float64) {
	if pensionable <= 0 {
		return 0, 0
	}
	base := pensionable
	if r.MonthlyCap != nil && base > *r.MonthlyCap {
		base = *r.MonthlyCap
	}
	return roundShillings(base * r.EmployeeRate), roundShillings(base * r.EmployerRate)
}

// PayComponent is one earning or deduction applied to an employee.
type PayComponent struct {
	Code        string  `json:"code"`
	Name        string  `json:"name"`
	Kind        string  `json:"kind"` // earning | deduction
	Amount      float64 `json:"amount"`
	Taxable     bool    `json:"taxable"`
	Pensionable bool    `json:"pensionable"`
}

// PayslipInput is everything needed to compute one payslip.
type PayslipInput struct {
	EmployeeNo      string
	EmployeeName    string
	DepartmentCode  string
	Currency        string
	MonthlyBasic    float64
	WorkingDays     float64
	UnpaidLeaveDays float64
	// ProRata is how an unpaid absence reduces basic pay: ProRataFixed30 (the
	// default, and what Finance's payroll sheet and the HR app do),
	// ProRataWorkingDays or ProRataCalendarDays. Empty means the default.
	ProRata string
	// CalendarDays is the number of days in the pay month, and UnpaidCalendar
	// the days of unpaid leave counted as calendar days (weekends inside the
	// leave included). Only the fixed_30 and calendar_days methods read these
	// two; working_days reads WorkingDays and UnpaidLeaveDays.
	CalendarDays   float64
	UnpaidCalendar float64
	Components     []PayComponent
	Bands          []TaxBand
	Statutory      []StatutoryRate
}

// PayslipLine is one line of the computed payslip.
type PayslipLine struct {
	ComponentCode string  `json:"component_code"`
	Name          string  `json:"name"`
	Kind          string  `json:"kind"` // earning | deduction | statutory
	Amount        float64 `json:"amount"`
	Seq           int     `json:"seq"`
}

// ComputedPayslip is one employee's pay for one period.
type ComputedPayslip struct {
	EmployeeNo      string        `json:"employee_no"`
	EmployeeName    string        `json:"employee_name"`
	DepartmentCode  string        `json:"department_code"`
	Currency        string        `json:"currency"`
	Basic           float64       `json:"basic"`
	EarnedBasic     float64       `json:"earned_basic"`
	Allowances      float64       `json:"allowances"`
	Gross           float64       `json:"gross"`
	TaxableGross    float64       `json:"taxable_gross"`
	PAYE            float64       `json:"paye"`
	NSSFEmployee    float64       `json:"nssf_employee"`
	NSSFEmployer    float64       `json:"nssf_employer"`
	OtherDeductions float64       `json:"other_deductions"`
	TotalDeductions float64       `json:"total_deductions"`
	Net             float64       `json:"net"`
	WorkingDays     float64       `json:"working_days"`
	UnpaidLeaveDays float64       `json:"unpaid_leave_days"`
	Lines           []PayslipLine `json:"lines"`
}

// ComputePayslip turns one employee's pay data into a payslip.
//
// The order matters and is the order a payslip is read in: earn the basic,
// add the allowances, decide what of that is taxable and what is pensionable,
// apply the statutory contributions, apply PAYE, then take the voluntary
// deductions off what is left.
func ComputePayslip(in PayslipInput) ComputedPayslip {
	out := ComputedPayslip{
		EmployeeNo:      in.EmployeeNo,
		EmployeeName:    in.EmployeeName,
		DepartmentCode:  in.DepartmentCode,
		Currency:        in.Currency,
		Basic:           roundShillings(in.MonthlyBasic),
		WorkingDays:     in.WorkingDays,
		UnpaidLeaveDays: in.UnpaidLeaveDays,
	}
	if out.Currency == "" {
		out.Currency = "UGX"
	}

	// Unpaid absence reduces the basic pro rata, by the company's method.
	// Unpaid leave that did not reduce pay would make the leave type's
	// `paid = false` mean nothing.
	out.EarnedBasic = earnedBasic(in)

	seq := 0
	addLine := func(code, name, kind string, amount float64) {
		seq++
		out.Lines = append(out.Lines, PayslipLine{
			ComponentCode: code, Name: name, Kind: kind, Amount: roundShillings(amount), Seq: seq,
		})
	}
	addLine("BASIC", "Basic pay", "earning", out.EarnedBasic)

	// Basic pay is both taxable and pensionable everywhere this runs; the
	// components decide for themselves.
	taxable := out.EarnedBasic
	pensionable := out.EarnedBasic

	for _, comp := range in.Components {
		// Each component is a payslip line in whole shillings, so the lines
		// add up to the totals printed under them.
		amount := roundShillings(comp.Amount)
		if amount <= 0 {
			continue
		}
		switch comp.Kind {
		case "earning":
			out.Allowances += amount
			if comp.Taxable {
				taxable += amount
			}
			if comp.Pensionable {
				pensionable += amount
			}
			addLine(comp.Code, comp.Name, "earning", amount)
		case "deduction":
			out.OtherDeductions += amount
			addLine(comp.Code, comp.Name, "deduction", amount)
		}
	}

	out.Allowances = roundShillings(out.Allowances)
	out.Gross = roundShillings(out.EarnedBasic + out.Allowances)
	out.TaxableGross = roundShillings(taxable)

	for _, rate := range in.Statutory {
		employee, employer := rate.ContributionOn(pensionable)
		if employee == 0 && employer == 0 {
			continue
		}
		// NSSF is named explicitly on the payslip totals because finance posts
		// it to its own payable account; anything else statutory joins the
		// other deductions.
		if rate.Code == "NSSF" {
			out.NSSFEmployee += employee
			out.NSSFEmployer += employer
		} else {
			out.OtherDeductions += employee
		}
		if employee > 0 {
			addLine(rate.Code, rate.Name+" (employee)", "statutory", employee)
		}
	}
	out.NSSFEmployee = roundShillings(out.NSSFEmployee)
	out.NSSFEmployer = roundShillings(out.NSSFEmployer)

	// PAYE is charged on employment income. The employee's NSSF contribution is
	// not an allowable deduction against it in Uganda, so it is not netted off
	// the chargeable figure.
	out.PAYE = ComputePAYE(out.TaxableGross, in.Bands)
	if out.PAYE > 0 {
		addLine("PAYE", "PAYE", "statutory", out.PAYE)
	}

	out.OtherDeductions = roundShillings(out.OtherDeductions)
	out.TotalDeductions = roundShillings(out.PAYE + out.NSSFEmployee + out.OtherDeductions)
	out.Net = roundShillings(out.Gross - out.TotalDeductions)

	return out
}

// PeriodBounds turns a 'YYYY-MM' period into its first and last dates.
func PeriodBounds(period string) (start, end time.Time, err error) {
	start, err = time.Parse("2006-01", period)
	if err != nil {
		return time.Time{}, time.Time{}, ErrBadInput
	}
	start = start.UTC()
	end = start.AddDate(0, 1, -1)
	return start, end, nil
}

// LoadTaxBands returns the scale in force on a date, most recent effective
// version only.
func (s *Store) LoadTaxBands(ctx context.Context, scheme string, asOf time.Time) ([]TaxBand, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT seq, lower_bound, upper_bound, rate, base_tax
		FROM erp_tax_bands
		WHERE scheme = $1
		  AND effective_from = (
		      SELECT MAX(effective_from) FROM erp_tax_bands
		      WHERE scheme = $1 AND effective_from <= $2::date
		  )
		ORDER BY seq`, scheme, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaxBand
	for rows.Next() {
		var b TaxBand
		if err := rows.Scan(&b.Seq, &b.LowerBound, &b.UpperBound, &b.Rate, &b.BaseTax); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// LoadStatutoryRates returns the active contributions in force on a date.
func (s *Store) LoadStatutoryRates(ctx context.Context, asOf time.Time) ([]StatutoryRate, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (code) code, name, employee_rate, employer_rate, monthly_cap
		FROM erp_statutory_rates
		WHERE active = true AND effective_from <= $1::date
		ORDER BY code, effective_from DESC`, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StatutoryRate
	for rows.Next() {
		var r StatutoryRate
		if err := rows.Scan(&r.Code, &r.Name, &r.EmployeeRate, &r.EmployerRate, &r.MonthlyCap); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ErrUnknownTaxTable means a table that does not exist was asked for.
var ErrUnknownTaxTable = errors.New("unknown PAYE table")

// PayrollTaxTableSetting is the PAYE table Finance defined, as last received.
type PayrollTaxTableSetting struct {
	// TaxTable is "2023" or "2026"; empty means Finance cleared it.
	TaxTable string `json:"tax_table"`
	// EffectiveFrom: the table applies to pay periods ending on or after it.
	EffectiveFrom *string    `json:"effective_from,omitempty"`
	SetBy         string     `json:"set_by"`
	SetAt         *time.Time `json:"set_at,omitempty"`
	ReceivedAt    time.Time  `json:"received_at"`
}

// TaxTableChoice is the table a run uses and where it came from.
type TaxTableChoice struct {
	Table   string
	Default string
	// Source is "finance" or "pay_date".
	Source string
	ReadAt *time.Time
}

// GetTaxTableSetting returns what Finance last sent, or nil if never.
func (s *Store) GetTaxTableSetting(ctx context.Context) (*PayrollTaxTableSetting, error) {
	var t PayrollTaxTableSetting
	var eff *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT tax_table, effective_from, set_by, set_at, received_at
		FROM erp_payroll_tax_table_setting WHERE only_row`).
		Scan(&t.TaxTable, &eff, &t.SetBy, &t.SetAt, &t.ReceivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if eff != nil {
		d := eff.Format("2006-01-02")
		t.EffectiveFrom = &d
	}
	return &t, nil
}

// SetTaxTableSetting stores what Finance sent. Finance keeps the history; this
// keeps the last value so payroll runs when Finance is unreachable.
func (s *Store) SetTaxTableSetting(ctx context.Context, in PayrollTaxTableSetting) (*PayrollTaxTableSetting, error) {
	if in.TaxTable != "" && in.TaxTable != "2023" && in.TaxTable != "2026" {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTaxTable, in.TaxTable)
	}
	var eff any
	if in.EffectiveFrom != nil && *in.EffectiveFrom != "" {
		d, err := time.Parse("2006-01-02", *in.EffectiveFrom)
		if err != nil {
			return nil, ErrBadInput
		}
		eff = d
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO erp_payroll_tax_table_setting (only_row, tax_table, effective_from, set_by, set_at, received_at)
		VALUES (TRUE, $1, $2, $3, $4, NOW())
		ON CONFLICT (only_row) DO UPDATE SET tax_table = EXCLUDED.tax_table,
		  effective_from = EXCLUDED.effective_from, set_by = EXCLUDED.set_by,
		  set_at = EXCLUDED.set_at, received_at = NOW()`,
		in.TaxTable, eff, in.SetBy, in.SetAt); err != nil {
		return nil, err
	}
	return s.GetTaxTableSetting(ctx)
}

// TaxTableFor is the table a period uses: Finance's setting when it names one
// that applies to the period, else the table the period's date picks.
func (s *Store) TaxTableFor(ctx context.Context, scheme string, periodEnd time.Time) (TaxTableChoice, error) {
	def, err := s.DefaultTaxTable(ctx, scheme, periodEnd)
	if err != nil {
		return TaxTableChoice{}, err
	}
	choice := TaxTableChoice{Table: def, Default: def, Source: "pay_date"}
	set, err := s.GetTaxTableSetting(ctx)
	if err != nil {
		return TaxTableChoice{}, err
	}
	if set == nil || set.TaxTable == "" {
		return choice, nil
	}
	if set.EffectiveFrom != nil && periodEnd.Format("2006-01-02") < *set.EffectiveFrom {
		return choice, nil
	}
	read := set.ReceivedAt
	choice.Table, choice.Source, choice.ReadAt = set.TaxTable, "finance", &read
	return choice, nil
}

// DefaultTaxTable is the code of the table the date picks: the scale in force on asOf.
func (s *Store) DefaultTaxTable(ctx context.Context, scheme string, asOf time.Time) (string, error) {
	var code *string
	err := s.pool.QueryRow(ctx, `
		SELECT to_char(MAX(effective_from), 'YYYY') FROM erp_tax_bands
		WHERE scheme = $1 AND effective_from <= $2::date`, scheme, asOf).Scan(&code)
	if err != nil {
		return "", err
	}
	if code == nil {
		return "", fmt.Errorf("no %s tax bands effective on %s", scheme, asOf.Format("2006-01-02"))
	}
	return *code, nil
}

// LoadTaxBandsForTable returns the bands of the named table (the newest scale
// taking effect in that year).
func (s *Store) LoadTaxBandsForTable(ctx context.Context, scheme, table string) ([]TaxBand, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT seq, lower_bound, upper_bound, rate, base_tax
		FROM erp_tax_bands
		WHERE scheme = $1
		  AND effective_from = (
		      SELECT MAX(effective_from) FROM erp_tax_bands
		      WHERE scheme = $1 AND to_char(effective_from, 'YYYY') = $2
		  )
		ORDER BY seq`, scheme, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaxBand
	for rows.Next() {
		var b TaxBand
		if err := rows.Scan(&b.Seq, &b.LowerBound, &b.UpperBound, &b.Rate, &b.BaseTax); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTaxTable, table)
	}
	return out, nil
}
