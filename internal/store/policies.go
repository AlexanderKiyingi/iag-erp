package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Policies staff read and sign.
//
// A signature is for one revision, whose text is kept. Changing the text makes
// a new revision that everybody is asked to sign again.

type Policy struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Revision    int       `json:"revision"`
	Version     string    `json:"version"`
	Body        string    `json:"body"`
	DocumentURL string    `json:"document_url"`
	Active      bool      `json:"active"`
	PublishedAt time.Time `json:"published_at"`
	// SignedCount and StaffCount are about people working here now.
	SignedCount int `json:"signed_count"`
	StaffCount  int `json:"staff_count"`
}

type PolicySigner struct {
	EmployeeNo string     `json:"employee_no"`
	Name       string     `json:"name"`
	SignedAt   *time.Time `json:"signed_at,omitempty"`
}

// workingStaff is everybody a policy applies to.
const workingStaff = `e.status IN ('active', 'on_leave')`

const policyColumns = `p.id, p.name, p.revision, v.version, v.body, v.document_url, p.active, v.published_at,
	(SELECT COUNT(*)::int FROM erp_policy_signatures g JOIN erp_employees e ON e.id = g.employee_id
	  WHERE g.policy_id = p.id AND g.revision = p.revision AND e.status IN ('active', 'on_leave')),
	(SELECT COUNT(*)::int FROM erp_employees e WHERE e.status IN ('active', 'on_leave'))`

const policyFrom = `FROM erp_policies p
	JOIN erp_policy_revisions v ON v.policy_id = p.id AND v.revision = p.revision`

func scanPolicy(row pgx.Row) (*Policy, error) {
	var p Policy
	err := row.Scan(&p.ID, &p.Name, &p.Revision, &p.Version, &p.Body, &p.DocumentURL, &p.Active,
		&p.PublishedAt, &p.SignedCount, &p.StaffCount)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &p, nil
}

func (s *Store) listPolicies(ctx context.Context, where string, args ...any) ([]Policy, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+policyColumns+` `+policyFrom+` WHERE `+where+
		` ORDER BY p.active DESC, p.name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Policy{}
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *Store) ListPolicies(ctx context.Context) ([]Policy, error) {
	return s.listPolicies(ctx, `TRUE`)
}

// PoliciesToSign is the active policies this person has not signed as they
// stand now.
func (s *Store) PoliciesToSign(ctx context.Context, employeeNo string) ([]Policy, error) {
	return s.listPolicies(ctx, `p.active AND NOT EXISTS (
		SELECT 1 FROM erp_policy_signatures g JOIN erp_employees e ON e.id = g.employee_id
		WHERE g.policy_id = p.id AND g.revision = p.revision AND e.employee_no = $1)`, employeeNo)
}

func (s *Store) GetPolicy(ctx context.Context, id uuid.UUID) (*Policy, error) {
	return scanPolicy(s.pool.QueryRow(ctx, `SELECT `+policyColumns+` `+policyFrom+` WHERE p.id = $1`, id))
}

// ListPolicySigners is everybody working here, with when they signed the
// current revision. Those still to sign come first.
func (s *Store) ListPolicySigners(ctx context.Context, id uuid.UUID) ([]PolicySigner, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.employee_no, TRIM(e.first_name || ' ' || e.last_name), g.signed_at
		FROM erp_policies p
		CROSS JOIN erp_employees e
		LEFT JOIN erp_policy_signatures g
		       ON g.policy_id = p.id AND g.revision = p.revision AND g.employee_id = e.id
		WHERE p.id = $1 AND `+workingStaff+`
		ORDER BY g.signed_at DESC NULLS FIRST, 2`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PolicySigner{}
	for rows.Next() {
		var p PolicySigner
		if err := rows.Scan(&p.EmployeeNo, &p.Name, &p.SignedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PolicyInput is used to create and to change. On a change, a nil field is
// left as it is.
type PolicyInput struct {
	Name        *string `json:"name"`
	Version     *string `json:"version"`
	Body        *string `json:"body"`
	DocumentURL *string `json:"document_url"`
	Active      *bool   `json:"active"`
	// AskAgain starts a new revision even though the text is the same.
	AskAgain bool `json:"ask_again"`
}

func (in PolicyInput) apply(p *Policy) error {
	set := func(to *string, from *string) {
		if from != nil {
			*to = strings.TrimSpace(*from)
		}
	}
	set(&p.Name, in.Name)
	set(&p.Version, in.Version)
	set(&p.Body, in.Body)
	set(&p.DocumentURL, in.DocumentURL)
	if in.Active != nil {
		p.Active = *in.Active
	}
	if p.Version == "" {
		p.Version = "1.0"
	}
	if p.Name == "" || (p.Body == "" && p.DocumentURL == "") {
		return ErrBadInput
	}
	// Staff click this link, so it has to be an ordinary web address.
	if p.DocumentURL != "" {
		if u, err := url.Parse(p.DocumentURL); err != nil || u.Scheme != "https" || u.Host == "" {
			return ErrBadInput
		}
	}
	return nil
}

func policyWriteError(err error) error {
	if err != nil && strings.Contains(err.Error(), "erp_policies_active_name_idx") {
		return fmt.Errorf("%w: there is already a policy with that name", ErrConflict)
	}
	return err
}

func (s *Store) CreatePolicy(ctx context.Context, in PolicyInput) (*Policy, error) {
	p := Policy{Active: true}
	if err := in.apply(&p); err != nil {
		return nil, err
	}
	var id uuid.UUID
	if err := s.pool.QueryRow(ctx, `
		WITH made AS (INSERT INTO erp_policies (name, active) VALUES ($1, $2) RETURNING id, revision)
		INSERT INTO erp_policy_revisions (policy_id, revision, version, body, document_url)
		SELECT id, revision, $3, $4, $5 FROM made RETURNING policy_id`,
		p.Name, p.Active, p.Version, p.Body, p.DocumentURL).Scan(&id); err != nil {
		return nil, policyWriteError(err)
	}
	return s.GetPolicy(ctx, id)
}

func (s *Store) UpdatePolicy(ctx context.Context, id uuid.UUID, in PolicyInput) (*Policy, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Locked, so a signature cannot land on the text while it is replaced.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM erp_policies WHERE id = $1 FOR UPDATE`, id); err != nil {
		return nil, err
	}
	p, err := scanPolicy(tx.QueryRow(ctx, `SELECT `+policyColumns+` `+policyFrom+` WHERE p.id = $1`, id))
	if err != nil {
		return nil, err
	}
	was := *p
	if err := in.apply(p); err != nil {
		return nil, err
	}
	if in.AskAgain || p.Body != was.Body || p.DocumentURL != was.DocumentURL {
		p.Revision++
		if _, err := tx.Exec(ctx, `
			INSERT INTO erp_policy_revisions (policy_id, revision, version, body, document_url)
			VALUES ($1, $2, $3, $4, $5)`, id, p.Revision, p.Version, p.Body, p.DocumentURL); err != nil {
			return nil, err
		}
	} else if p.Version != was.Version {
		if _, err := tx.Exec(ctx, `UPDATE erp_policy_revisions SET version = $3
			WHERE policy_id = $1 AND revision = $2`, id, p.Revision, p.Version); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE erp_policies SET name = $2, active = $3, revision = $4, updated_at = NOW()
		WHERE id = $1`, id, p.Name, p.Active, p.Revision); err != nil {
		return nil, policyWriteError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetPolicy(ctx, id)
}

// SignPolicy records that a person signed the revision they were shown. If the
// policy changed while they were reading, they have to read it again.
func (s *Store) SignPolicy(ctx context.Context, id uuid.UUID, revision int, employeeNo string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var current int
	var active bool
	err = tx.QueryRow(ctx, `SELECT revision, active FROM erp_policies WHERE id = $1 FOR UPDATE`, id).Scan(&current, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !active {
		return fmt.Errorf("%w: this policy is no longer in use", ErrConflict)
	}
	if revision != current {
		return fmt.Errorf("%w: this policy has changed since you opened it", ErrConflict)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO erp_policy_signatures (policy_id, revision, employee_id, signed_name)
		SELECT $1, $2, id, TRIM(first_name || ' ' || last_name) FROM erp_employees WHERE employee_no = $3
		ON CONFLICT DO NOTHING`, id, revision, employeeNo); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
