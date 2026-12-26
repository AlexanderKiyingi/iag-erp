package store

import (
	"context"
	"fmt"
)

// PayrollBlockers is what has to be true before payroll may be switched on,
// in plain words; empty when it is ready. Finance must have chosen the PAYE
// table in force (the rule is that Finance confirms it against URA), and the
// staff being paid must have pay set up.
func (s *Store) PayrollBlockers(ctx context.Context) ([]string, error) {
	out := []string{}
	t, err := s.GetTaxTableSetting(ctx)
	if err != nil {
		return nil, err
	}
	if t == nil || t.TaxTable == "" {
		out = append(out, "Finance has not chosen the PAYE table in force")
	}
	var withPay, without int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE EXISTS (SELECT 1 FROM erp_employee_compensation c
		         WHERE c.employee_id = e.id AND c.effective_from <= CURRENT_DATE)),
		       COUNT(*) FILTER (WHERE NOT EXISTS (SELECT 1 FROM erp_employee_compensation c
		         WHERE c.employee_id = e.id AND c.effective_from <= CURRENT_DATE))
		FROM erp_employees e WHERE e.status IN ('active', 'on_leave', 'probation')`).Scan(&withPay, &without); err != nil {
		return nil, err
	}
	if withPay == 0 {
		out = append(out, "no member of staff has pay set up")
	} else if without > 0 {
		out = append(out, fmt.Sprintf("%d working staff have no pay set up", without))
	}
	return out, nil
}
