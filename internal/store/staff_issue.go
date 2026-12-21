package store

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Items issued to staff from inventory (migration 034). The store (warehouse)
// hands the items over; HR records who holds which tagged asset and what gear
// each person was given from stock.

// IssuePerson is who items are being issued to.
type IssuePerson struct {
	ID         uuid.UUID
	EmployeeNo string
	Name       string
	// Department is what the store knows the department by: its code, else its name.
	Department string
	Status     string
}

func (s *Store) PersonForIssue(ctx context.Context, employeeNo string) (IssuePerson, error) {
	var p IssuePerson
	err := s.pool.QueryRow(ctx, `
		SELECT e.id, e.employee_no, TRIM(e.first_name || ' ' || e.last_name), COALESCE(NULLIF(d.code, ''), d.name, ''), e.status
		FROM erp_employees e LEFT JOIN erp_departments d ON d.id = e.department_id
		WHERE e.employee_no = $1`, strings.TrimSpace(employeeNo)).Scan(&p.ID, &p.EmployeeNo, &p.Name, &p.Department, &p.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if err == nil && p.Status == "terminated" {
		return p, refuse("%s no longer works here", p.Name)
	}
	if err == nil && p.Department == "" {
		return p, refuse("%s has no department; give them one first, so the store knows whose stock it is", p.Name)
	}
	return p, err
}

// IssuedAsset and IssuedStock are what the store handed over.
type IssuedAsset struct {
	Tag, Name, SKU, Class, Condition string
}

type IssuedStock struct {
	SKU, Name, UOM string
	Qty            float64
}

var protectiveWords = regexp.MustCompile(`(?i)helmet|glove|boot|vest|goggle|overall|mask|ear ?(plug|muff)|apron|coat|harness|gumboot|ppe`)

// itemKind is the kind HR files an inventory asset under.
func itemKind(name, class string) string {
	switch {
	case protectiveWords.MatchString(name):
		return "protective_gear"
	case regexp.MustCompile(`(?i)\bkeys?\b`).MatchString(name):
		return "key"
	case class == "equipment":
		return "device"
	case class == "consumable":
		return "protective_gear"
	}
	return "other"
}

func itemCondition(c string) string {
	c = strings.ToLower(strings.TrimSpace(c))
	if oneOf(c, "new", "good", "worn", "damaged", "lost") {
		return c
	}
	return "good"
}

// RecordInventoryIssue writes what the store handed to p: each asset onto
// HR's register as held by them, and each counted item as given.
func (s *Store) RecordInventoryIssue(ctx context.Context, p IssuePerson, actor, issueNo string, assets []IssuedAsset, stock []IssuedStock) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var names []string
		for _, a := range assets {
			var id uuid.UUID
			err := tx.QueryRow(ctx, `
				INSERT INTO erp_staff_items (tag, name, kind, condition, source, sku)
				VALUES ($1, $2, $3, $4, 'inventory', $5)
				ON CONFLICT ((lower(tag))) DO UPDATE SET name = EXCLUDED.name, kind = EXCLUDED.kind, condition = EXCLUDED.condition,
					source = 'inventory', sku = EXCLUDED.sku, active = true, updated_at = NOW()
				RETURNING id`, a.Tag, firstNonEmpty(a.Name, a.Tag), itemKind(a.Name, a.Class), itemCondition(a.Condition), a.SKU).Scan(&id)
			if err != nil {
				return err
			}
			// The store is the truth about who holds it: a hand-over HR never
			// recorded as returned is closed before the new one opens.
			if _, err := tx.Exec(ctx, `UPDATE erp_staff_item_issues SET returned_on = $2, condition_back = 'good'
				WHERE item_id = $1 AND returned_on IS NULL`, id, todayHR()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_item_issues (item_id, employee_id, issued_on, issued_by_employee_no)
				VALUES ($1, $2, $3, $4)`, id, p.ID, todayHR(), actor); err != nil {
				return err
			}
			names = append(names, firstNonEmpty(a.Name, a.Tag)+" "+a.Tag)
		}
		for _, st := range stock {
			if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_stock_issues (employee_id, sku, name, uom, qty, issue_no, issued_on, issued_by_employee_no)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, p.ID, st.SKU, firstNonEmpty(st.Name, st.SKU), firstNonEmpty(st.UOM, "ea"), st.Qty,
				issueNo, todayHR(), actor); err != nil {
				return err
			}
			names = append(names, trimQty(st.Qty)+" × "+firstNonEmpty(st.Name, st.SKU))
		}
		if len(names) == 0 {
			return nil
		}
		title := names[0] + " was issued to you"
		if len(names) > 1 {
			title = strings.Join(names, ", ") + " were issued to you"
		}
		if len([]rune(title)) > 200 {
			title = string([]rune(title)[:197]) + "…"
		}
		pid := p.ID
		return notice(ctx, tx, &pid, title, "/me")
	})
}

func trimQty(q float64) string {
	b, _ := json.Marshal(q)
	return string(b)
}

// ListStockIssues is the gear given from stock, newest first; employeeNo
// narrows it to one person.
func (s *Store) ListStockIssues(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `
		SELECT g.id, e.employee_no, TRIM(e.first_name || ' ' || e.last_name) AS name, e.status = 'terminated' AS holder_left,
		       g.sku, g.name AS item, g.uom, g.qty, g.issue_no, g.issued_on, g.issued_by_employee_no
		FROM erp_staff_stock_issues g JOIN erp_employees e ON e.id = g.employee_id
		WHERE ($1 = '' OR e.employee_no = $1)
		ORDER BY g.issued_on DESC, g.created_at DESC
		LIMIT 1000`, strings.TrimSpace(employeeNo))
}

// StaffItemFacts is what a return or an edit needs to know about an item.
type StaffItemFacts struct {
	Tag, Source string
	Held        bool
}

func (s *Store) StaffItemFacts(ctx context.Context, id uuid.UUID) (StaffItemFacts, error) {
	var f StaffItemFacts
	err := s.pool.QueryRow(ctx, `
		SELECT i.tag, i.source, EXISTS (SELECT 1 FROM erp_staff_item_issues x WHERE x.item_id = i.id AND x.returned_on IS NULL)
		FROM erp_staff_items i WHERE i.id = $1`, id).Scan(&f.Tag, &f.Source, &f.Held)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}
