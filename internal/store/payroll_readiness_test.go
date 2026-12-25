package store

import (
	"context"
	"strings"
	"testing"
)

func TestPayrollBlockers(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	var before *PayrollTaxTableSetting
	before, _ = f.store.GetTaxTableSetting(ctx)
	t.Cleanup(func() {
		if before == nil {
			_, _ = pool.Exec(context.Background(), `DELETE FROM erp_payroll_tax_table_setting`)
		} else {
			_, _ = f.store.SetTaxTableSetting(context.Background(), *before)
		}
	})
	_, _ = pool.Exec(ctx, `DELETE FROM erp_payroll_tax_table_setting`)
	f.newEmployee("PAYLESS", "")

	got, err := f.store.PayrollBlockers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, "; ")
	if !strings.Contains(joined, "PAYE table") || !strings.Contains(joined, "pay set up") {
		t.Fatalf("blockers = %q, want the PAYE table and missing pay named", joined)
	}
	if _, err := f.store.SetTaxTableSetting(ctx, PayrollTaxTableSetting{TaxTable: "2026", SetBy: "finance"}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.store.PayrollBlockers(ctx)
	if strings.Contains(strings.Join(got, "; "), "PAYE table") {
		t.Fatalf("blockers = %v after Finance chose a table", got)
	}
}
