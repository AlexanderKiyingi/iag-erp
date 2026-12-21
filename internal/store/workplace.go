package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Safety incidents, medical checks, and the items staff hold.

type IncidentInput struct {
	Kind        string `json:"kind"`
	Severity    string `json:"severity"`
	Site        string `json:"site"`
	HappenedOn  string `json:"happened_on"`
	Description string `json:"description"`
}

const incidentSelect = `SELECT i.id, i.incident_no, i.kind, i.severity, i.site, i.happened_on, i.description, i.days_lost, i.fix,
	i.status, i.closed_on, COALESCE(TRIM(e.first_name || ' ' || e.last_name), '') AS reported_by
	FROM erp_safety_incidents i LEFT JOIN erp_employees e ON e.id = i.reported_by_employee_id`

// ReportIncident is open to everybody who works here: the one nobody reports is
// the one that happens again.
func (s *Store) ReportIncident(ctx context.Context, in IncidentInput, actor string) (json.RawMessage, error) {
	day, err := parseDay(in.HappenedOn)
	in.Description = strings.TrimSpace(in.Description)
	if err != nil || in.Description == "" || len(in.Description) > 10000 ||
		!oneOf(in.Kind, "near_miss", "injury", "property_damage") || !oneOf(in.Severity, "low", "medium", "high") {
		return nil, ErrBadInput
	}
	if day.After(todayHR()) {
		return nil, refuse("that day has not come yet")
	}
	var id uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		ref, err := nextRef(ctx, tx, "INC")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO erp_safety_incidents (incident_no, kind, severity, site, happened_on, description, reported_by_employee_id)
			VALUES ($1, $2, $3, $4, $5, $6, (SELECT id FROM erp_employees WHERE employee_no = $7)) RETURNING id`,
			ref, in.Kind, in.Severity, strings.TrimSpace(in.Site), day, in.Description, actor).Scan(&id)
	})
	if err != nil {
		return nil, err
	}
	return jsonRow(ctx, s.pool, incidentSelect+` WHERE i.id = $1`, id)
}

func oneOf(v string, of ...string) bool {
	for _, o := range of {
		if v == o {
			return true
		}
	}
	return false
}

// ListIncidents is everything, or what one person reported.
func (s *Store) ListIncidents(ctx context.Context, reportedBy string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, incidentSelect+` WHERE $1 = '' OR e.employee_no = $1 ORDER BY i.happened_on DESC, i.incident_no DESC`, reportedBy)
}

func (s *Store) CloseIncident(ctx context.Context, id uuid.UUID, fix string, daysLost int, actor string) error {
	fix = strings.TrimSpace(fix)
	if fix == "" {
		return refuse("describe the fix")
	}
	if daysLost < 0 || daysLost > 5000 {
		return ErrBadInput
	}
	tag, err := s.pool.Exec(ctx, `UPDATE erp_safety_incidents SET status = 'closed', fix = $2, days_lost = $3, closed_on = $4,
		closed_by_employee_no = $5, updated_at = NOW() WHERE id = $1 AND status = 'open'`, id, fix, daysLost, todayHR(), actor)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

type MedicalInput struct {
	EmployeeNo string `json:"employee_no"`
	CheckedOn  string `json:"checked_on"`
	Outcome    string `json:"outcome"`
	NextDueOn  string `json:"next_due_on"`
}

func (s *Store) RecordMedical(ctx context.Context, in MedicalInput, actor string) error {
	on, err := parseDay(in.CheckedOn)
	if err != nil {
		return err
	}
	next, err := parseDay(in.NextDueOn)
	if err != nil || !oneOf(in.Outcome, "fit", "fit_with_limits", "not_fit") {
		return ErrBadInput
	}
	if on.After(todayHR()) || !next.After(on) {
		return refuse("the next check must be later than this one, and this one cannot be in the future")
	}
	p, err := findStaffer(ctx, s.pool, in.EmployeeNo)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO erp_medical_checks (employee_id, checked_on, outcome, next_due_on, recorded_by_employee_no)
		VALUES ($1, $2, $3, $4, $5)`, p.id, on, in.Outcome, next, actor)
	return err
}

// ListMedicals is the latest check of everybody still here.
func (s *Store) ListMedicals(ctx context.Context) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT * FROM (SELECT DISTINCT ON (m.employee_id) m.id, e.employee_no,
		TRIM(e.first_name || ' ' || e.last_name) AS name, e.job_title, m.checked_on, m.outcome, m.next_due_on
		FROM erp_medical_checks m JOIN erp_employees e ON e.id = m.employee_id WHERE e.status <> 'terminated'
		ORDER BY m.employee_id, m.checked_on DESC, m.created_at DESC) x ORDER BY next_due_on`)
}

// ---------------------------------------------------------------------------
// Items issued to staff
// ---------------------------------------------------------------------------

const itemSelect = `SELECT i.id, i.tag, i.name, i.kind, i.condition, i.active, i.source, i.sku, COALESCE(e.employee_no, '') AS employee_no,
	COALESCE(TRIM(e.first_name || ' ' || e.last_name), '') AS held_by, COALESCE(e.status = 'terminated', false) AS holder_left, x.issued_on
	FROM erp_staff_items i LEFT JOIN erp_staff_item_issues x ON x.item_id = i.id AND x.returned_on IS NULL
	LEFT JOIN erp_employees e ON e.id = x.employee_id`

func (s *Store) ListItems(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, itemSelect+` WHERE i.active AND ($1 = '' OR e.employee_no = $1) ORDER BY i.tag`, employeeNo)
}

type ItemInput struct {
	Tag       string `json:"tag"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Condition string `json:"condition"`
	Active    *bool  `json:"active"`
}

func (s *Store) SaveItem(ctx context.Context, id *uuid.UUID, in ItemInput) (json.RawMessage, error) {
	in.Tag, in.Name = strings.TrimSpace(in.Tag), strings.TrimSpace(in.Name)
	if in.Tag == "" || in.Name == "" || !oneOf(in.Kind, "device", "protective_gear", "key", "other") ||
		!oneOf(in.Condition, "new", "good", "worn", "damaged", "lost") {
		return nil, ErrBadInput
	}
	active := in.Active == nil || *in.Active
	var saved uuid.UUID
	var err error
	// Items come from inventory (migration 034): a new one is registered in
	// Inventory, then issued here. Items typed in before that can still be
	// corrected or retired; inventory's own are changed in Inventory.
	if id == nil {
		return nil, refuse("items come from inventory: register it in Inventory, then issue it with Issue items")
	}
	var source string
	if err := s.pool.QueryRow(ctx, `SELECT source FROM erp_staff_items WHERE id = $1`, *id).Scan(&source); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if source == "inventory" {
		return nil, refuse("this item is kept in Inventory; change it there")
	}
	err = s.pool.QueryRow(ctx, `UPDATE erp_staff_items i SET tag = $2, name = $3, kind = $4, condition = $5, active = $6, updated_at = NOW()
		WHERE id = $1 AND ($6 OR NOT EXISTS (SELECT 1 FROM erp_staff_item_issues x WHERE x.item_id = i.id AND x.returned_on IS NULL))
		RETURNING id`, id, in.Tag, in.Name, in.Kind, in.Condition, active).Scan(&saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refuse("somebody still holds this item; record its return first")
	}
	if err != nil {
		if strings.Contains(err.Error(), "erp_staff_items_tag_idx") {
			return nil, refuse("another item already has the tag %s", in.Tag)
		}
		return nil, err
	}
	return jsonRow(ctx, s.pool, itemSelect+` WHERE i.id = $1`, saved)
}

func (s *Store) IssueItem(ctx context.Context, id uuid.UUID, employeeNo, actor string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := findStaffer(ctx, tx, employeeNo)
		if err != nil {
			return err
		}
		if p.status == "terminated" {
			return refuse("%s no longer works here", p.name)
		}
		var tag, name string
		var source string
		err = tx.QueryRow(ctx, `SELECT tag, name, source FROM erp_staff_items WHERE id = $1 AND active AND condition <> 'lost' FOR UPDATE`, id).Scan(&tag, &name, &source)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("this item is lost or no longer in use")
		}
		if err != nil {
			return err
		}
		if source == "inventory" {
			return refuse("%s is kept in Inventory; issue it with Issue items", tag)
		}
		done, err := tx.Exec(ctx, `INSERT INTO erp_staff_item_issues (item_id, employee_id, issued_on, issued_by_employee_no) VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING`, id, p.id, todayHR(), actor)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return refuse("somebody already holds this item")
		}
		return notice(ctx, tx, p.id, name+" "+tag+" was issued to you", "/me")
	})
}

func (s *Store) ReturnItem(ctx context.Context, id uuid.UUID, condition string) error {
	if !oneOf(condition, "good", "worn", "damaged", "lost") {
		return ErrBadInput
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE erp_staff_item_issues SET returned_on = $2, condition_back = $3 WHERE item_id = $1 AND returned_on IS NULL`,
			id, todayHR(), condition)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("nobody holds this item")
		}
		_, err = tx.Exec(ctx, `UPDATE erp_staff_items SET condition = $2, updated_at = NOW() WHERE id = $1`, id, condition)
		return err
	})
}

func (s *Store) ItemHistory(ctx context.Context, id uuid.UUID) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT TRIM(e.first_name || ' ' || e.last_name) AS name, x.issued_on, x.returned_on, x.condition_back
		FROM erp_staff_item_issues x JOIN erp_employees e ON e.id = x.employee_id WHERE x.item_id = $1 ORDER BY x.issued_on DESC`, id)
}
