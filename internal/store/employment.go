package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Probation, contract ends and leaving. The dates are the ones on the staff
// form (attrs.probationEnd, attrs.contractEnd), so a change made here shows
// there, and the other way round.

type EmploymentInput struct {
	// Action is "confirm", "extend_probation" or "renew".
	Action string `json:"action"`
	Until  string `json:"until"`
	// Permanent renews without an end date.
	Permanent bool   `json:"permanent"`
	Note      string `json:"note"`
}

func (s *Store) ChangeEmployment(ctx context.Context, employeeNo string, in EmploymentInput, actor string) error {
	in.Note = strings.TrimSpace(in.Note)
	today := todayHR()
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := findStaffer(ctx, tx, employeeNo)
		if err != nil {
			return err
		}
		if sameNo(p.no, actor) {
			return refuse("somebody else has to decide on your own employment")
		}
		if p.status == "terminated" {
			return refuse("%s no longer works here", p.name)
		}
		was := func(key string) string {
			v, _ := p.attrs[key].(string)
			if len(v) > 10 {
				v = v[:10]
			}
			return v
		}
		var action, from, to, say string
		switch in.Action {
		case "confirm":
			if p.status != "probation" {
				return refuse("%s is not on probation", p.name)
			}
			action, from, to, say = "confirmed", was("probationEnd"), today.Format(dayLayout), "Your employment has been confirmed"
			_, err = tx.Exec(ctx, `UPDATE erp_employees SET status = 'active', attrs = attrs || jsonb_build_object('confirmedOn', $2::text), updated_at = NOW()
				WHERE id = $1`, p.id, to)
		case "extend_probation":
			if p.status != "probation" {
				return refuse("%s is not on probation", p.name)
			}
			until, err2 := parseDay(in.Until)
			if err2 != nil {
				return err2
			}
			if in.Note == "" {
				return refuse("give a reason")
			}
			if until.Before(today) || until.Format(dayLayout) <= was("probationEnd") {
				return refuse("choose a date after the current one")
			}
			// Employment Act 2006, section 67: six months, and once more at most.
			if p.hiredOn != nil && until.After(p.hiredOn.AddDate(1, 0, 0)) {
				return refuse("probation cannot run past 12 months in total")
			}
			action, from, to, say = "probation_extended", was("probationEnd"), until.Format(dayLayout),
				"Your probation was extended to "+dayText(until)+": "+in.Note
			_, err = tx.Exec(ctx, `UPDATE erp_employees SET attrs = attrs || jsonb_build_object('probationEnd', $2::text), updated_at = NOW() WHERE id = $1`, p.id, to)
		case "renew":
			action, from, say = "renewed", was("contractEnd"), "Your contract was renewed"
			if in.Permanent {
				_, err = tx.Exec(ctx, `UPDATE erp_employees SET employment_type = 'permanent', attrs = attrs - 'contractEnd', updated_at = NOW() WHERE id = $1`, p.id)
				break
			}
			until, err2 := parseDay(in.Until)
			if err2 != nil {
				return err2
			}
			if !until.After(today) || until.Format(dayLayout) <= from {
				return refuse("the new end date must be later than the current one")
			}
			to = until.Format(dayLayout)
			_, err = tx.Exec(ctx, `UPDATE erp_employees SET attrs = attrs || jsonb_build_object('contractEnd', $2::text), updated_at = NOW() WHERE id = $1`, p.id, to)
		default:
			return ErrBadInput
		}
		if err != nil {
			return err
		}
		if err := employmentEvent(ctx, tx, p.id, action, from, to, in.Note, actor); err != nil {
			return err
		}
		return notice(ctx, tx, p.id, say, "/me")
	})
	if err != nil {
		return err
	}
	if emp, err := s.GetEmployee(ctx, employeeNo); err == nil {
		s.emitEmployeeUpdated(ctx, emp)
	}
	return nil
}

func sameNo(a, b string) bool {
	return a != "" && strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func employmentEvent(ctx context.Context, q querier, id *uuid.UUID, action, from, to, note, actor string) error {
	_, err := q.Exec(ctx, `INSERT INTO erp_employment_events (employee_id, action, from_value, to_value, note, actor_employee_no)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, action, from, to, note, actor)
	return err
}

func (s *Store) EmploymentHistory(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT ev.action, ev.from_value, ev.to_value, ev.note, ev.created_at,
		COALESCE(TRIM(a.first_name || ' ' || a.last_name), '') AS actor_name
		FROM erp_employment_events ev JOIN erp_employees e ON e.id = ev.employee_id
		LEFT JOIN erp_employees a ON a.employee_no = ev.actor_employee_no
		WHERE e.employee_no = $1 ORDER BY ev.created_at DESC`, employeeNo)
}

// ---------------------------------------------------------------------------
// Leaving
// ---------------------------------------------------------------------------

var exitReasons = []string{"Resignation", "End of contract", "End of probation", "Redundancy", "Dismissal", "Long-term sickness", "Retirement", "Death"}

type ExitInput struct {
	LastDay      string `json:"last_day"`
	Reason       string `json:"reason"`
	SuccessorNo  string `json:"successor_employee_no"`
	PayNotice    bool   `json:"pay_notice"`
	PaySeverance bool   `json:"pay_severance"`
	DoNotRehire  bool   `json:"-"`
}

// PlanExit sets somebody's last day. The people reporting to them move over,
// and their record closes the day after. Final pay is worked out on the final
// settlement, from the pay and leave records.
func (s *Store) PlanExit(ctx context.Context, employeeNo string, in ExitInput, actor string) error {
	err := s.inTx(ctx, func(tx pgx.Tx) error { return s.planExit(ctx, tx, employeeNo, in, actor) })
	if err != nil {
		return err
	}
	return s.ApplyExits(ctx)
}

func (s *Store) planExit(ctx context.Context, tx pgx.Tx, employeeNo string, in ExitInput, actor string) error {
	day, err := parseDay(in.LastDay)
	if err != nil || !slices.Contains(exitReasons, in.Reason) {
		return ErrBadInput
	}
	p, err := findStaffer(ctx, tx, employeeNo)
	if err != nil {
		return err
	}
	if sameNo(p.no, actor) {
		return refuse("somebody else has to set your last day")
	}
	if p.status == "terminated" {
		return refuse("%s has already left", p.name)
	}
	if p.hiredOn != nil && day.Before(*p.hiredOn) {
		return refuse("the last day is before the start date")
	}
	if in.Reason != "Dismissal" {
		var dismissed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_dismissals ds JOIN erp_disciplinary_cases dc ON dc.id = ds.case_id
			WHERE dc.employee_id = $1 AND ds.status = 'approved')`, p.id).Scan(&dismissed); err != nil {
			return err
		}
		if dismissed {
			return refuse("%s's dismissal was approved; their last day comes from it", p.name)
		}
	}
	var successor *uuid.UUID
	if p.isManager {
		next := in.SuccessorNo
		if next == "" {
			next = p.managerNo
		}
		if next == "" || sameNo(next, p.no) {
			return refuse("choose who takes over the people reporting to %s", p.name)
		}
		n, err := findStaffer(ctx, tx, next)
		if err != nil {
			return err
		}
		if n.status == "terminated" {
			return refuse("%s no longer works here", n.name)
		}
		successor = n.id
	}
	if _, err := tx.Exec(ctx, `INSERT INTO erp_exits (employee_id, last_day, reason, pay_notice, pay_severance, do_not_rehire, successor_id, set_by_employee_no)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (employee_id) WHERE status = 'planned' DO UPDATE SET last_day = EXCLUDED.last_day, reason = EXCLUDED.reason,
		  pay_notice = EXCLUDED.pay_notice, pay_severance = EXCLUDED.pay_severance, do_not_rehire = EXCLUDED.do_not_rehire,
		  successor_id = EXCLUDED.successor_id, set_by_employee_no = EXCLUDED.set_by_employee_no, updated_at = NOW()`,
		p.id, day, in.Reason, in.PayNotice, in.PaySeverance, in.DoNotRehire, successor, actor); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE erp_employees SET attrs = attrs || jsonb_build_object('terminationDate', $2::text, 'leavingReason', $3::text), updated_at = NOW()
		WHERE id = $1`, p.id, day.Format(dayLayout), in.Reason); err != nil {
		return err
	}
	return employmentEvent(ctx, tx, p.id, "exit_set", "", day.Format(dayLayout), in.Reason, actor)
}

func (s *Store) CancelExit(ctx context.Context, employeeNo, actor string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := findStaffer(ctx, tx, employeeNo)
		if err != nil {
			return err
		}
		if sameNo(p.no, actor) {
			return ErrForbidden
		}
		tag, err := tx.Exec(ctx, `UPDATE erp_exits x SET status = 'cancelled', updated_at = NOW() WHERE employee_id = $1 AND status = 'planned'
			AND NOT EXISTS (SELECT 1 FROM erp_dismissals ds JOIN erp_disciplinary_cases dc ON dc.id = ds.case_id
			                WHERE dc.employee_id = x.employee_id AND ds.status = 'approved')`, p.id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("there is no planned exit that can be cancelled")
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_employees SET attrs = attrs - 'terminationDate' - 'leavingReason', updated_at = NOW() WHERE id = $1`, p.id); err != nil {
			return err
		}
		return employmentEvent(ctx, tx, p.id, "exit_set", "", "", "Cancelled", actor)
	})
}

func (s *Store) ListExits(ctx context.Context) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT e.employee_no, TRIM(e.first_name || ' ' || e.last_name) AS name, x.last_day, x.reason,
		x.pay_notice, x.pay_severance, x.do_not_rehire, x.status, x.created_at
		FROM erp_exits x JOIN erp_employees e ON e.id = x.employee_id WHERE x.status <> 'cancelled' ORDER BY x.last_day DESC LIMIT 1000`)
}

// ApplyExits closes the records of everybody whose last day has passed. It runs
// every hour and after each exit set for a day gone by.
func (s *Store) ApplyExits(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT x.id FROM erp_exits x WHERE x.status = 'planned' AND x.last_day < $1 ORDER BY x.last_day`, todayHR())
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	var failed error
	for _, id := range due {
		var no string
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			var person uuid.UUID
			var successor *uuid.UUID
			var lastDay time.Time
			// Claimed by its status, so two instances do not both do it.
			err := tx.QueryRow(ctx, `UPDATE erp_exits SET status = 'done', updated_at = NOW() WHERE id = $1 AND status = 'planned'
				RETURNING employee_id, successor_id, last_day`, id).Scan(&person, &successor, &lastDay)
			if err != nil {
				return err
			}
			if successor != nil {
				if _, err := tx.Exec(ctx, `UPDATE erp_employees SET manager_id = $2, updated_at = NOW()
					WHERE manager_id = $1 AND id <> $2 AND status <> 'terminated'`, person, successor); err != nil {
					return err
				}
			}
			if err := tx.QueryRow(ctx, `UPDATE erp_employees SET status = 'terminated', updated_at = NOW() WHERE id = $1 RETURNING employee_no`, person).Scan(&no); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE erp_suspensions SET outcome = 'dismissed', returned_on = $2, updated_at = NOW() WHERE employee_id = $1 AND outcome = ''`, person, lastDay.AddDate(0, 0, 1)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM erp_roster_days WHERE employee_id = $1 AND work_date > $2`, person, lastDay); err != nil {
				return err
			}
			return employmentEvent(ctx, tx, &person, "left", "", lastDay.Format(dayLayout), "", "")
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			// Keep going: one exit that will not apply must not hold back
			// everybody else's. The error still reaches the caller.
			failed = errors.Join(failed, err)
			continue
		}
		if emp, err := s.GetEmployee(ctx, no); err == nil {
			s.emitEmployeeUpdated(ctx, emp)
		}
	}
	return failed
}
