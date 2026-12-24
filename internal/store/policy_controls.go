package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The policy controls agreed on 2026-12-21, as large HR systems apply them:
// approval limits and money rates need somebody besides HR to confirm them;
// whoever approved something does not also pay it; casual rates are pay
// figures; limited HR sees its own departments' casual workers; six months
// is a hard stop for casual work; managers claim for their own casual workers;
// and a request never waits on somebody who has left.

// DepartmentsOf is the department codes of a set of staff.
func (s *Store) DepartmentsOf(ctx context.Context, nos []string) ([]string, error) {
	out := []string{}
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(DISTINCT d.code), '{}') FROM erp_employees e
		JOIN erp_departments d ON d.id = e.department_id WHERE e.employee_no = ANY($1)`, nos).Scan(&out)
	return out, err
}

// ---------------------------------------------------------------------------
// Settings HR cannot change alone
// ---------------------------------------------------------------------------

// The two groups of settings that need confirming. Their JSON names are the
// settings' own, so a proposal is applied by decoding it over the settings.
type settingLimits struct {
	DirectorAbove    float64 `json:"director_above"`
	FinanceLoanAbove float64 `json:"finance_loan_above"`
}

type settingRates struct {
	OvertimeMultiplier float64         `json:"overtime_multiplier"`
	RestDayMultiplier  float64         `json:"rest_day_multiplier"`
	NightAllowance     float64         `json:"night_allowance"`
	PerDiem            []PerDiemRate   `json:"per_diem"`
	Allowances         []AllowanceType `json:"allowances"`
	// PayrollProRata changes what everyone is paid for a month with unpaid
	// leave, so it is confirmed by Finance like the money rates.
	PayrollProRata string `json:"payroll_pro_rata"`
}

func limitsOf(h HRSettings) settingLimits {
	return settingLimits{DirectorAbove: h.DirectorAbove, FinanceLoanAbove: h.FinanceLoanAbove}
}

func ratesOf(h HRSettings) settingRates {
	return settingRates{OvertimeMultiplier: h.OvertimeMultiplier, RestDayMultiplier: h.RestDayMultiplier,
		NightAllowance: h.NightAllowance, PerDiem: h.PerDiem, Allowances: h.Allowances, PayrollProRata: h.PayrollProRata}
}

// SettingChange is a change to limits or rates waiting for, or given, a decision.
type SettingChange struct {
	ID           uuid.UUID       `json:"id"`
	ChangeNo     string          `json:"change_no"`
	Kind         string          `json:"kind"`
	Previous     json.RawMessage `json:"previous"`
	Proposed     json.RawMessage `json:"proposed"`
	ProposedBy   string          `json:"proposed_by"`
	ProposedByMe bool            `json:"proposed_by_me"`
	Status       string          `json:"status"`
	DecidedBy    string          `json:"decided_by"`
	DecisionNote string          `json:"decision_note"`
	DecidedAt    *time.Time      `json:"decided_at"`
	CreatedAt    time.Time       `json:"created_at"`
	// ConfirmedBy is the desk that decides it: "Director" or "Finance".
	ConfirmedBy string `json:"confirmed_by"`
}

// SettingsAnswer is the settings in force and what is waiting to change them.
type SettingsAnswer struct {
	HRSettings
	Pending []SettingChange `json:"pending"`
}

const settingChangeSelect = `SELECT c.id, c.change_no, c.kind, c.previous, c.proposed,
	COALESCE(TRIM(p.first_name || ' ' || p.last_name), ''), c.proposed_by_employee_no = $1, c.status,
	COALESCE(TRIM(d.first_name || ' ' || d.last_name), ''), c.decision_note, c.decided_at, c.created_at
	FROM erp_hr_setting_changes c
	LEFT JOIN erp_employees p ON p.employee_no = c.proposed_by_employee_no
	LEFT JOIN erp_employees d ON d.employee_no = NULLIF(c.decided_by_employee_no, '')`

func (s *Store) settingChanges(ctx context.Context, q querier, viewer, where string, args ...any) ([]SettingChange, error) {
	rows, err := q.Query(ctx, settingChangeSelect+` WHERE `+where+` ORDER BY c.created_at DESC LIMIT 50`, append([]any{viewer}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SettingChange{}
	for rows.Next() {
		var c SettingChange
		if err := rows.Scan(&c.ID, &c.ChangeNo, &c.Kind, &c.Previous, &c.Proposed, &c.ProposedBy, &c.ProposedByMe,
			&c.Status, &c.DecidedBy, &c.DecisionNote, &c.DecidedAt, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.ConfirmedBy = map[string]string{"limits": "Director", "rates": "Finance"}[c.Kind]
		out = append(out, c)
	}
	return out, rows.Err()
}

// SettingsWithPending is the settings and the changes waiting on them.
func (s *Store) SettingsWithPending(ctx context.Context, viewer string) (SettingsAnswer, error) {
	set, err := s.HRSettings(ctx)
	if err != nil {
		return SettingsAnswer{HRSettings: set}, err
	}
	pending, err := s.settingChanges(ctx, s.pool, viewer, `c.status = 'pending'`)
	return SettingsAnswer{HRSettings: set, Pending: pending}, err
}

// ListSettingChanges is the recent changes to limits and rates, decided or not.
func (s *Store) ListSettingChanges(ctx context.Context, viewer string) ([]SettingChange, error) {
	return s.settingChanges(ctx, s.pool, viewer, `true`)
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// ProposeHRSettings saves what HR may change alone at once, and turns a change
// to the approval limits or the money rates into a proposal for the director
// or Finance. A new proposal of the same kind replaces one still waiting.
func (s *Store) ProposeHRSettings(ctx context.Context, in HRSettings, actor string) (SettingsAnswer, error) {
	if err := in.check(); err != nil {
		return SettingsAnswer{HRSettings: in}, err
	}
	if actor == "" {
		return SettingsAnswer{HRSettings: in}, ErrForbidden
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE erp_hr_setting_changes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		current, err := s.HRSettings(ctx)
		if err != nil {
			return err
		}
		next := in
		if next.PayrollProRata == "" {
			next.PayrollProRata = current.PayrollProRata // an omitted field is no change
		}
		in = next
		propose := func(kind string, was, want any) error {
			if sameJSON(was, want) {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE erp_hr_setting_changes SET status = 'withdrawn', decided_at = NOW(),
				decision_note = 'Replaced by a newer change' WHERE kind = $1 AND status = 'pending'`, kind); err != nil {
				return err
			}
			ref, err := nextRef(ctx, tx, "SET")
			if err != nil {
				return err
			}
			before, _ := json.Marshal(was)
			after, _ := json.Marshal(want)
			_, err = tx.Exec(ctx, `INSERT INTO erp_hr_setting_changes (change_no, kind, previous, proposed, proposed_by_employee_no)
				VALUES ($1, $2, $3, $4, $5)`, ref, kind, before, after, actor)
			return err
		}
		if err := propose("limits", limitsOf(current), limitsOf(in)); err != nil {
			return err
		}
		if err := propose("rates", ratesOf(current), ratesOf(in)); err != nil {
			return err
		}
		// What waits for a decision stays as it is until then.
		next.DirectorAbove, next.FinanceLoanAbove = current.DirectorAbove, current.FinanceLoanAbove
		next.OvertimeMultiplier, next.RestDayMultiplier, next.NightAllowance = current.OvertimeMultiplier, current.RestDayMultiplier, current.NightAllowance
		next.PerDiem, next.Allowances = current.PerDiem, current.Allowances
		next.PayrollProRata = current.PayrollProRata
		return saveSettings(ctx, tx, next)
	})
	if err != nil {
		return SettingsAnswer{HRSettings: in}, err
	}
	return s.SettingsWithPending(ctx, actor)
}

func saveSettings(ctx context.Context, q querier, in HRSettings) error {
	if err := in.check(); err != nil {
		return err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO erp_hr_settings (data) VALUES ($1)
		ON CONFLICT (only_row) DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`, raw)
	return err
}

// DecideSettingChange is the director deciding a change to limits, or Finance a
// change to rates. Nobody decides their own proposal.
func (s *Store) DecideSettingChange(ctx context.Context, id uuid.UUID, approve bool, note string, d Desk) (SettingsAnswer, error) {
	note = strings.TrimSpace(note)
	if d.EmployeeNo == "" {
		return SettingsAnswer{}, ErrForbidden
	}
	if !approve && note == "" {
		return SettingsAnswer{}, refuse("say why, so HR knows what to change")
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var kind, status, proposer string
		var proposed []byte
		err := tx.QueryRow(ctx, `SELECT kind, status, proposed_by_employee_no, proposed FROM erp_hr_setting_changes
			WHERE id = $1 FOR UPDATE`, id).Scan(&kind, &status, &proposer, &proposed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if (kind == "limits" && !d.Director) || (kind == "rates" && !d.Finance) {
			return ErrForbidden
		}
		if status != "pending" {
			return refuse("this change has already been decided")
		}
		if sameNo(proposer, d.EmployeeNo) {
			return refuse("somebody other than who proposed it has to confirm it")
		}
		to := "rejected"
		if approve {
			to = "approved"
			set, err := s.HRSettings(ctx)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(proposed, &set); err != nil {
				return err
			}
			if err := saveSettings(ctx, tx, set); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_hr_setting_changes SET status = $2, decided_by_employee_no = $3,
			decision_note = $4, decided_at = NOW() WHERE id = $1`, id, to, d.EmployeeNo, note); err != nil {
			return err
		}
		p, err := findStaffer(ctx, tx, proposer)
		if err != nil {
			return nil // the proposer has no staff record any more: nobody to tell
		}
		what := map[string]string{"limits": "approval limits", "rates": "allowance rates"}[kind]
		title := "Your change to the " + what + " was confirmed"
		if !approve {
			title = "Your change to the " + what + " was sent back: " + note
		}
		return notice(ctx, tx, p.id, title, "/settings")
	})
	if err != nil {
		return SettingsAnswer{}, err
	}
	return s.SettingsWithPending(ctx, d.EmployeeNo)
}

// WithdrawSettingChange takes back a proposal still waiting.
func (s *Store) WithdrawSettingChange(ctx context.Context, id uuid.UUID, actor string) (SettingsAnswer, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE erp_hr_setting_changes SET status = 'withdrawn', decided_by_employee_no = $2,
		decided_at = NOW(), decision_note = 'Withdrawn' WHERE id = $1 AND status = 'pending'`, id, actor)
	if err == nil && tag.RowsAffected() == 0 {
		err = refuse("this change is not waiting any more")
	}
	if err != nil {
		return SettingsAnswer{}, err
	}
	return s.SettingsWithPending(ctx, actor)
}
