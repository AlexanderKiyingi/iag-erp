package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Review sign-off.
//
// Three different people sign a shared review: the manager who wrote it, then
// the employee, whose signature is the acknowledgement, then HR, who closes
// it. Sending a review back to the manager voids what was signed.

const (
	PartyManager  = "manager"
	PartyEmployee = "employee"
	PartyHR       = "hr"
)

type ReviewSignature struct {
	Party      string    `json:"party"`
	SignerNo   string    `json:"signer_employee_no"`
	SignedName string    `json:"signed_name"`
	Comment    string    `json:"comment"`
	SignedAt   time.Time `json:"signed_at"`
}

// reviewManagerNo is who signs as manager: the reviewer, or the line manager
// when no reviewer was named.
const reviewManagerNo = `COALESCE(
	(SELECT x.employee_no FROM erp_employees x WHERE x.id = r.reviewer_employee_id),
	(SELECT x.employee_no FROM erp_employees x WHERE x.id = e.manager_id), '')`

func (s *Store) reviewSignatures(ctx context.Context, reviewID uuid.UUID) ([]ReviewSignature, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT g.party, e.employee_no, g.signed_name, g.comment, g.signed_at
		FROM erp_review_signatures g JOIN erp_employees e ON e.id = g.employee_id
		WHERE g.review_id = $1 AND g.voided_at IS NULL ORDER BY g.signed_at`, reviewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewSignature{}
	for rows.Next() {
		var g ReviewSignature
		if err := rows.Scan(&g.Party, &g.SignerNo, &g.SignedName, &g.Comment, &g.SignedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// checkReviewSigner is the rule: who may sign as each party, and when. signed
// maps a party to the employee number that signed for it.
func checkReviewSigner(party, status, employeeNo, managerNo, signerNo string, signed map[string]string) error {
	if status != "shared" && status != "acknowledged" {
		return fmt.Errorf("%w: a review is signed once it has been shared", ErrConflict)
	}
	if signed[party] != "" {
		return fmt.Errorf("%w: this is already signed", ErrConflict)
	}
	switch party {
	case PartyManager:
		if managerNo == "" {
			return fmt.Errorf("%w: this review has no reviewer, and the person has no manager on file", ErrConflict)
		}
		if signerNo != managerNo || signerNo == employeeNo {
			return ErrForbidden
		}
	case PartyEmployee:
		if signerNo != employeeNo {
			return ErrForbidden
		}
		if signed[PartyManager] == "" {
			return fmt.Errorf("%w: the manager signs first", ErrConflict)
		}
	case PartyHR:
		if signed[PartyManager] == "" || signed[PartyEmployee] == "" {
			return fmt.Errorf("%w: HR signs after the manager and the employee", ErrConflict)
		}
		// Three parties means three people.
		if signerNo == employeeNo || signerNo == signed[PartyManager] {
			return fmt.Errorf("%w: someone else in HR has to sign this one", ErrConflict)
		}
	default:
		return ErrBadInput
	}
	return nil
}

// SignReview signs for one party. The handler has already checked that a
// signer for HR holds HR's permission.
func (s *Store) SignReview(ctx context.Context, id uuid.UUID, party, signerNo, comment string) (*PerformanceReview, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var status, employeeNo, managerNo string
	err = tx.QueryRow(ctx, `SELECT r.status, e.employee_no, `+reviewManagerNo+`
		FROM erp_performance_reviews r JOIN erp_employees e ON e.id = r.employee_id
		WHERE r.id = $1 FOR UPDATE OF r`, id).Scan(&status, &employeeNo, &managerNo)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	signed := map[string]string{}
	rows, err := tx.Query(ctx, `SELECT g.party, e.employee_no FROM erp_review_signatures g
		JOIN erp_employees e ON e.id = g.employee_id WHERE g.review_id = $1 AND g.voided_at IS NULL`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p, no string
		if err := rows.Scan(&p, &no); err != nil {
			rows.Close()
			return nil, err
		}
		signed[p] = no
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := checkReviewSigner(party, status, employeeNo, managerNo, signerNo, signed); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO erp_review_signatures (review_id, party, employee_id, signed_name, comment)
		SELECT $1, $2, id, TRIM(first_name || ' ' || last_name), $4 FROM erp_employees WHERE employee_no = $3`,
		id, party, signerNo, strings.TrimSpace(comment)); err != nil {
		return nil, err
	}
	// The employee's signature is the acknowledgement.
	if _, err := tx.Exec(ctx, `UPDATE erp_performance_reviews SET
		  status = CASE WHEN $2::bool THEN 'acknowledged' ELSE status END,
		  acknowledged_at = CASE WHEN $2::bool THEN NOW() ELSE acknowledged_at END,
		  updated_at = NOW()
		WHERE id = $1`, id, party == PartyEmployee); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetReview(ctx, id)
}

// ReviewToSign is a review waiting on one person, and what they sign as.
type ReviewToSign struct {
	Party  string             `json:"party"`
	Review *PerformanceReview `json:"review"`
}

// ReviewsToSign is the reviews waiting on this person as manager or employee.
func (s *Store) ReviewsToSign(ctx context.Context, employeeNo string) ([]ReviewToSign, error) {
	rows, err := s.pool.Query(ctx, `
		WITH open AS (
		    SELECT r.id, r.status, r.created_at, e.employee_no, `+reviewManagerNo+` AS manager_no,
		           EXISTS (SELECT 1 FROM erp_review_signatures g WHERE g.review_id = r.id
		                   AND g.party = 'manager' AND g.voided_at IS NULL) AS manager_signed
		    FROM erp_performance_reviews r JOIN erp_employees e ON e.id = r.employee_id
		    WHERE r.status IN ('shared', 'acknowledged'))
		SELECT id, CASE WHEN employee_no = $1 THEN 'employee' ELSE 'manager' END
		FROM open
		WHERE (employee_no = $1 AND status = 'shared' AND manager_signed)
		   OR (manager_no = $1 AND employee_no <> $1 AND NOT manager_signed)
		ORDER BY created_at LIMIT 50`, employeeNo)
	if err != nil {
		return nil, err
	}
	type found struct {
		id    uuid.UUID
		party string
	}
	var list []found
	for rows.Next() {
		var f found
		if err := rows.Scan(&f.id, &f.party); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []ReviewToSign{}
	for _, f := range list {
		review, err := s.GetReview(ctx, f.id)
		if err != nil {
			return nil, err
		}
		out = append(out, ReviewToSign{Party: f.party, Review: review})
	}
	return out, nil
}
