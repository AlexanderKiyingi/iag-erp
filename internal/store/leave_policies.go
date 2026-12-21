package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Leave policies (migration 033): the rule the service carries leave over by,
// and the one the HR app shows. Fields arrive as the app's form sends them,
// strings included, and leave as plain JSON.

// LeavePolicyInput is a policy as the HR app's form sends it.
type LeavePolicyInput struct {
	Name                     string `json:"name"`
	LeaveType                string `json:"leave_type"`
	EmploymentType           string `json:"employment_type"`
	Department               string `json:"department"`
	Accrual                  string `json:"accrual"`
	AnnualGrant              string `json:"annual_grant"`
	CarryForward             string `json:"carry_forward"`
	CarryForwardCap          string `json:"carry_forward_cap"`
	CarryForwardExpiryMonths string `json:"carry_forward_expiry_months"`
	Encashment               string `json:"encashment"`
	BlackoutStart            string `json:"blackout_start"`
	BlackoutEnd              string `json:"blackout_end"`
	BlackoutNote             string `json:"blackout_note"`
	Status                   string `json:"status"`
	Notes                    string `json:"notes"`
}

const leavePolicySelect = `
	SELECT p.id, p.name, p.leave_type, p.employment_type, p.department, p.accrual, p.annual_grant,
	       p.carry_forward, p.carry_forward_cap, p.carry_forward_expiry_months, p.encashment,
	       to_char(p.blackout_start, 'YYYY-MM-DD') AS blackout_start, to_char(p.blackout_end, 'YYYY-MM-DD') AS blackout_end,
	       p.blackout_note, p.status, p.notes, p.created_at, p.updated_at
	FROM erp_leave_policies p`

func (s *Store) ListLeavePolicies(ctx context.Context) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, leavePolicySelect+` ORDER BY p.status, p.name, p.created_at`)
}

func optionalNumber(raw, label string, max float64) (*float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil || n < 0 || n > max {
		return nil, refuse("%s is a number of days from 0 to %g", label, max)
	}
	return &n, nil
}

type leavePolicyRow struct {
	name, leaveType, employmentType, department, accrual string
	grant                                                *float64
	carry                                                string
	cap                                                  float64
	expiry                                               int
	encash                                               bool
	blackoutStart, blackoutEnd                           *string
	blackoutNote, status, notes                          string
}

func (in LeavePolicyInput) row() (leavePolicyRow, error) {
	var r leavePolicyRow
	r.name = strings.TrimSpace(in.Name)
	if r.name == "" {
		return r, refuse("Give the policy a name")
	}
	if len([]rune(r.name)) > 120 {
		return r, refuse("A policy name is at most 120 characters")
	}
	r.leaveType = strings.TrimSpace(in.LeaveType)
	r.employmentType = strings.TrimSpace(in.EmploymentType)
	r.department = strings.TrimSpace(in.Department)
	r.accrual = firstNonEmpty(strings.TrimSpace(in.Accrual), "Fixed annual")
	var err error
	if r.grant, err = optionalNumber(in.AnnualGrant, "The annual grant", 366); err != nil {
		return r, err
	}
	switch strings.ToLower(strings.TrimSpace(in.CarryForward)) {
	case "", "none", "no":
		r.carry = "none"
	case "capped":
		r.carry = "capped"
	case "uncapped":
		r.carry = "uncapped"
	default:
		return r, refuse("Carry-forward is None, Capped or Uncapped")
	}
	cap, err := optionalNumber(in.CarryForwardCap, "The carry-forward cap", 366)
	if err != nil {
		return r, err
	}
	if cap != nil {
		r.cap = *cap
	}
	if r.carry == "capped" && r.cap <= 0 {
		return r, refuse("A capped carry-forward needs a cap: the most days that may be carried")
	}
	if raw := strings.TrimSpace(in.CarryForwardExpiryMonths); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 12 {
			return r, refuse("Carried days lapse after 0 to 12 months; 0 is never")
		}
		r.expiry = n
	}
	r.encash = strings.EqualFold(strings.TrimSpace(in.Encashment), "yes")
	for _, d := range []struct {
		raw string
		to  **string
	}{{in.BlackoutStart, &r.blackoutStart}, {in.BlackoutEnd, &r.blackoutEnd}} {
		if strings.TrimSpace(d.raw) == "" {
			continue
		}
		day, err := parseDay(d.raw)
		if err != nil {
			return r, refuse("Give the blackout dates as dates")
		}
		v := day.Format(dayLayout)
		*d.to = &v
	}
	if r.status, err = normaliseHolidayStatus(in.Status); err != nil {
		return r, refuse("A policy is Active or Inactive")
	}
	r.blackoutNote = strings.TrimSpace(in.BlackoutNote)
	r.notes = strings.TrimSpace(in.Notes)
	return r, nil
}

// SaveLeavePolicy adds a policy (id nil) or replaces one: the app's form sends
// every field.
func (s *Store) SaveLeavePolicy(ctx context.Context, id *uuid.UUID, in LeavePolicyInput) (json.RawMessage, error) {
	r, err := in.row()
	if err != nil {
		return nil, err
	}
	var saved uuid.UUID
	args := []any{r.name, r.leaveType, r.employmentType, r.department, r.accrual, r.grant, r.carry, r.cap, r.expiry,
		r.encash, r.blackoutStart, r.blackoutEnd, r.blackoutNote, r.status, r.notes}
	if id == nil {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO erp_leave_policies (name, leave_type, employment_type, department, accrual, annual_grant,
				carry_forward, carry_forward_cap, carry_forward_expiry_months, encashment,
				blackout_start, blackout_end, blackout_note, status, notes)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::date, $12::date, $13, $14, $15) RETURNING id`, args...).Scan(&saved)
	} else {
		err = s.pool.QueryRow(ctx, `
			UPDATE erp_leave_policies SET name = $2, leave_type = $3, employment_type = $4, department = $5, accrual = $6,
				annual_grant = $7, carry_forward = $8, carry_forward_cap = $9, carry_forward_expiry_months = $10,
				encashment = $11, blackout_start = $12::date, blackout_end = $13::date, blackout_note = $14,
				status = $15, notes = $16, updated_at = NOW()
			WHERE id = $1 RETURNING id`, append([]any{*id}, args...)...).Scan(&saved)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
	}
	if err != nil {
		return nil, err
	}
	return jsonRow(ctx, s.pool, leavePolicySelect+` WHERE p.id = $1`, saved)
}

// DeactivateLeavePolicy is the delete button: the policy stops applying and
// stays on file.
func (s *Store) DeactivateLeavePolicy(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE erp_leave_policies SET status = 'inactive', updated_at = NOW() WHERE id = $1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
