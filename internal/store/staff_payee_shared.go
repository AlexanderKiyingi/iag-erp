package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Two pieces of the payee-details rules added on 2026-12-22:
//
//  1. A number held by two people is allowed but flagged. The confirmer is told
//     who else holds it, and confirming needs a reason (shared_reason). Holders
//     are found by the keyed fingerprint under the current and every previous
//     key; only pending and confirmed details count, so a retired, superseded,
//     withdrawn or rejected holder does not.
//  2. A site supervisor (erp.change_payee_accounts_site) enters and withdraws
//     casual workers' details only for the sites assigned to them. Central HR
//     (erp.change_payee_accounts) is unscoped and assigns the sites.

// SharedHolder is another person who holds the same number.
type SharedHolder struct {
	Name   string `json:"name"`
	Number string `json:"number"` // staff number, or worker number for a casual
	Kind   string `json:"kind"`   // employee | casual
	Status string `json:"status"` // pending | confirmed
	Ref    string `json:"ref"`
}

// PayeeSharedReason is the confirmer's reason for one entry's shared number.
type PayeeSharedReason struct {
	ID     uuid.UUID `json:"id"`
	Reason string    `json:"reason"`
}

func sharedNote(h []SharedHolder) string {
	parts := make([]string, 0, len(h))
	for _, x := range h {
		parts = append(parts, fmt.Sprintf("%s (%s)", x.Name, x.Number))
	}
	return "this number is also held by " + strings.Join(parts, ", ")
}

// sharedHolders lists the other people whose pending or confirmed details carry
// the number of f (already opened). Fingerprints under every key are tried, and
// a number still in the clear is matched by value.
func (s *Store) sharedHolders(ctx context.Context, q querier, f PayeeAccountFull) ([]SharedHolder, error) {
	keys, err := s.payeeKeyring(true)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT COALESCE(TRIM(e.first_name || ' ' || e.last_name), c.name), COALESCE(e.employee_no, c.worker_no),
		CASE WHEN o.casual_id IS NULL THEN 'employee' ELSE 'casual' END, o.status, o.ref
		FROM erp_staff_payee_accounts o LEFT JOIN erp_employees e ON e.id = o.employee_id
		LEFT JOIN erp_casual_workers c ON c.id = o.casual_id
		WHERE o.id <> $1 AND o.status IN ('pending', 'confirmed')
		  AND (o.account_hash = ANY($2) OR o.account_number = $3)
		  AND COALESCE(o.employee_id, c.employee_id, o.casual_id) IS DISTINCT FROM
		      (SELECT COALESCE(x.employee_id, xc.employee_id, x.casual_id) FROM erp_staff_payee_accounts x
		       LEFT JOIN erp_casual_workers xc ON xc.id = x.casual_id WHERE x.id = $1)
		ORDER BY 1, 2, o.ref`, f.ID, keys.Hashes(f.FullAccountNumber), f.FullAccountNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SharedHolder{}
	for rows.Next() {
		var h SharedHolder
		if err := rows.Scan(&h.Name, &h.Number, &h.Kind, &h.Status, &h.Ref); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// SharedNumberHolder is one person on the shared-numbers report.
type SharedNumberHolder struct {
	Name   string `json:"name"`
	Number string `json:"number"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Ref    string `json:"ref"`
	// ConfirmReason is what the confirmer said when they confirmed a shared
	// number; empty for details still waiting.
	ConfirmReason string     `json:"confirm_reason"`
	ConfirmedBy   string     `json:"confirmed_by"`
	ConfirmedAt   *time.Time `json:"confirmed_at,omitempty"`
}

// SharedNumber is one number held by two or more people, masked.
type SharedNumber struct {
	AccountNumber string               `json:"account_number"` // ****1234
	Holders       []SharedNumberHolder `json:"holders"`
}

// SharedPayeeNumbers lists every number held by two or more people with
// pending or confirmed details. Numbers are masked to the last four and are
// grouped on the fingerprint, so nothing is opened or logged. The same number
// under a person and their own earlier casual record counts as one person.
func (s *Store) SharedPayeeNumbers(ctx context.Context) ([]SharedNumber, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.account_hash, a.account_last4, COALESCE(TRIM(e.first_name || ' ' || e.last_name), c.name), COALESCE(e.employee_no, c.worker_no),
		       CASE WHEN a.casual_id IS NULL THEN 'employee' ELSE 'casual' END, a.status, a.ref, a.shared_reason,
		       COALESCE(TRIM(d.first_name || ' ' || d.last_name), ''), a.confirmed_at,
		       COALESCE(a.employee_id, c.employee_id, a.casual_id)::text
		FROM erp_staff_payee_accounts a LEFT JOIN erp_employees e ON e.id = a.employee_id
		LEFT JOIN erp_casual_workers c ON c.id = a.casual_id
		LEFT JOIN erp_employees d ON d.employee_no = NULLIF(a.decided_by_employee_no, '')
		WHERE a.status IN ('pending', 'confirmed') AND a.account_hash <> ''
		  AND a.account_hash IN (SELECT o.account_hash FROM erp_staff_payee_accounts o LEFT JOIN erp_casual_workers oc ON oc.id = o.casual_id
		       WHERE o.status IN ('pending', 'confirmed') AND o.account_hash <> ''
		       GROUP BY o.account_hash HAVING COUNT(DISTINCT COALESCE(o.employee_id, oc.employee_id, o.casual_id)) > 1)
		ORDER BY a.account_last4, a.account_hash, 3, 4, a.ref`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SharedNumber{}
	idx := map[string]int{}
	for rows.Next() {
		var hash, last4, person string
		var h SharedNumberHolder
		if err := rows.Scan(&hash, &last4, &h.Name, &h.Number, &h.Kind, &h.Status, &h.Ref, &h.ConfirmReason, &h.ConfirmedBy, &h.ConfirmedAt, &person); err != nil {
			return nil, err
		}
		if h.Status != "confirmed" {
			h.ConfirmedBy, h.ConfirmedAt = "", nil
		}
		i, ok := idx[hash]
		if !ok {
			i = len(out)
			idx[hash] = i
			out = append(out, SharedNumber{AccountNumber: "****" + last4})
		}
		out[i].Holders = append(out[i].Holders, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].AccountNumber < out[j].AccountNumber })
	return out, nil
}

// ---------------------------------------------------------------------------
// Site-scoped entry
// ---------------------------------------------------------------------------

// PayeeScope is how far a caller may enter details. Central HR
// (erp.change_payee_accounts) is unscoped; a holder of only
// erp.change_payee_accounts_site is limited to casual workers at Sites.
type PayeeScope struct {
	Scoped bool
	Sites  []string
}

// UnscopedPayee is central HR.
var UnscopedPayee = PayeeScope{}

func (p PayeeScope) allowsSite(site string) error {
	if !p.Scoped {
		return nil
	}
	site = strings.TrimSpace(site)
	if site == "" {
		return refuse("this has no site, so only central HR can enter it")
	}
	for _, s := range p.Sites {
		if strings.EqualFold(strings.TrimSpace(s), site) {
			return nil
		}
	}
	return fmt.Errorf("%w: you are not assigned to the site %s", ErrForbidden, site)
}

// allows is allowsSite for a casual worker, saying who it was about.
func (p PayeeScope) allows(workerNo, site string) error {
	if err := p.allowsSite(site); err != nil {
		if errors.Is(err, ErrForbidden) {
			return fmt.Errorf("%w: %s works at %s, which is not one of your sites", ErrForbidden, workerNo, site)
		}
		return refuse("%s has no site recorded, so only central HR can enter their details", workerNo)
	}
	return nil
}

// scopeOfAccount checks a scoped caller may touch details already entered:
// casual workers at their sites only, never an employee's.
func (s *Store) scopeOfAccount(ctx context.Context, q querier, a PayeeAccount, p PayeeScope) error {
	if !p.Scoped {
		return nil
	}
	if a.PayeeKind != "casual" {
		return fmt.Errorf("%w: staff members' details are entered by central HR", ErrForbidden)
	}
	var site string
	if err := q.QueryRow(ctx, `SELECT site FROM erp_casual_workers WHERE worker_no = $1`, a.EmployeeNo).Scan(&site); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return p.allows(a.EmployeeNo, site)
}

// PayeeSite is one site a person may enter details for.
type PayeeSite struct {
	Site       string    `json:"site"`
	AssignedBy string    `json:"assigned_by"`
	AssignedAt time.Time `json:"assigned_at"`
}

// PayeeSiteAssignment is a person and their sites.
type PayeeSiteAssignment struct {
	EmployeeNo   string      `json:"employee_no"`
	EmployeeName string      `json:"employee_name"`
	Sites        []PayeeSite `json:"sites"`
}

// PayeeSitesOf is the sites a person may enter casual workers' details for.
func (s *Store) PayeeSitesOf(ctx context.Context, employeeNo string) ([]string, error) {
	return payeeSites(ctx, s.pool, employeeNo)
}

func payeeSites(ctx context.Context, q querier, employeeNo string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT site FROM erp_staff_payee_sites WHERE LOWER(employee_no) = LOWER($1) ORDER BY LOWER(site)`, strings.TrimSpace(employeeNo))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var site string
		if err := rows.Scan(&site); err != nil {
			return nil, err
		}
		out = append(out, site)
	}
	return out, rows.Err()
}

// ListPayeeSites is every person with sites (employeeNo empty), or one person's.
func (s *Store) ListPayeeSites(ctx context.Context, employeeNo string) ([]PayeeSiteAssignment, error) {
	employeeNo = strings.TrimSpace(employeeNo)
	if employeeNo != "" {
		var name, no string
		if err := s.pool.QueryRow(ctx, `SELECT employee_no, TRIM(first_name || ' ' || last_name) FROM erp_employees WHERE employee_no = $1`, employeeNo).Scan(&no, &name); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrNotFound
			}
			return nil, err
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT p.employee_no, COALESCE(TRIM(e.first_name || ' ' || e.last_name), ''), p.site,
		COALESCE(TRIM(b.first_name || ' ' || b.last_name), ''), p.assigned_at
		FROM erp_staff_payee_sites p LEFT JOIN erp_employees e ON e.employee_no = p.employee_no
		LEFT JOIN erp_employees b ON b.employee_no = NULLIF(p.assigned_by_employee_no, '')
		WHERE ($1 = '' OR p.employee_no = $1) ORDER BY p.employee_no, LOWER(p.site)`, employeeNo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PayeeSiteAssignment{}
	for rows.Next() {
		var no, name string
		var site PayeeSite
		if err := rows.Scan(&no, &name, &site.Site, &site.AssignedBy, &site.AssignedAt); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].EmployeeNo != no {
			out = append(out, PayeeSiteAssignment{EmployeeNo: no, EmployeeName: name, Sites: []PayeeSite{}})
		}
		out[len(out)-1].Sites = append(out[len(out)-1].Sites, site)
	}
	return out, rows.Err()
}

const maxPayeeSites = 50

// SetPayeeSites replaces the sites a person may enter casual workers' details
// for. Each site added or removed is kept in the history with who did it.
func (s *Store) SetPayeeSites(ctx context.Context, employeeNo string, sites []string, actorNo string) (PayeeSiteAssignment, error) {
	employeeNo = strings.TrimSpace(employeeNo)
	if strings.TrimSpace(actorNo) == "" {
		return PayeeSiteAssignment{}, ErrForbidden
	}
	want := map[string]string{}
	for _, x := range sites {
		x = strings.Join(strings.Fields(x), " ")
		if x == "" {
			continue
		}
		if len(x) > 100 {
			return PayeeSiteAssignment{}, refuse("a site name is at most 100 characters")
		}
		if _, dup := want[strings.ToLower(x)]; !dup {
			want[strings.ToLower(x)] = x
		}
	}
	if len(want) > maxPayeeSites {
		return PayeeSiteAssignment{}, refuse("at most %d sites for one person", maxPayeeSites)
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var no string
		if err := tx.QueryRow(ctx, `SELECT employee_no FROM erp_employees WHERE employee_no = $1 FOR UPDATE`, employeeNo).Scan(&no); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		have, err := payeeSites(ctx, tx, no)
		if err != nil {
			return err
		}
		held := map[string]string{}
		for _, h := range have {
			held[strings.ToLower(h)] = h
		}
		for k, h := range held {
			if _, keep := want[k]; keep {
				continue
			}
			if _, err := tx.Exec(ctx, `DELETE FROM erp_staff_payee_sites WHERE employee_no = $1 AND LOWER(site) = $2`, no, k); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_payee_site_events (employee_no, action, site, actor_employee_no) VALUES ($1, 'removed', $2, $3)`, no, h, actorNo); err != nil {
				return err
			}
		}
		for k, w := range want {
			if _, ok := held[k]; ok {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_payee_sites (employee_no, site, assigned_by_employee_no) VALUES ($1, $2, $3)`, no, w, actorNo); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_payee_site_events (employee_no, action, site, actor_employee_no) VALUES ($1, 'added', $2, $3)`, no, w, actorNo); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return PayeeSiteAssignment{}, err
	}
	got, err := s.ListPayeeSites(ctx, employeeNo)
	if err != nil {
		return PayeeSiteAssignment{}, err
	}
	if len(got) == 0 {
		var name string
		_ = s.pool.QueryRow(ctx, `SELECT TRIM(first_name || ' ' || last_name) FROM erp_employees WHERE employee_no = $1`, employeeNo).Scan(&name)
		return PayeeSiteAssignment{EmployeeNo: employeeNo, EmployeeName: name, Sites: []PayeeSite{}}, nil
	}
	return got[0], nil
}
