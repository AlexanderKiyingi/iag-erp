package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// What has to happen around a disciplinary case: a notice with the reasons and
// time to answer it, a suspension while it is looked into, and a dismissal that
// one person proposes and another approves.

// replyDays is the working days somebody has to answer a notice.
const replyDays = 5

// heard is whether a finding against somebody may be made: they answered the
// notice or had the time to, or a hearing has been held. The hearing counts for
// cases opened before notices were kept here, which went straight to one.
func (c *DisciplinaryCase) heard(today time.Time) bool {
	if c.RepliedOn != nil || (c.ReplyDueOn != nil && c.ReplyDueOn.Before(today)) {
		return true
	}
	return c.HearingOn != nil && c.HearingOn.In(hrZone).Format(dayLayout) <= today.Format(dayLayout)
}

func (s *Store) SendCaseNotice(ctx context.Context, id uuid.UUID, text, actor string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return refuse("write the reasons; they are what the person answers")
	}
	today := todayHR()
	due, err := s.addWorkingDays(ctx, today, replyDays)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var person uuid.UUID
		var status string
		err := tx.QueryRow(ctx, `UPDATE erp_disciplinary_cases SET notice_text = $2, notice_on = $3, reply_due_on = $4, updated_at = NOW()
			WHERE id = $1 AND notice_on IS NULL AND status IN ('reported', 'under_investigation', 'hearing_scheduled')
			RETURNING employee_id, status`, id, text, today, due).Scan(&person, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("a notice was already sent, or the case is decided")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO erp_disciplinary_events (case_id, from_status, to_status, note, actor_employee_no)
			VALUES ($1, $2, $2, $3, $4)`, id, status, "Notice sent, reply due "+dayText(due), actor); err != nil {
			return err
		}
		return notice(ctx, tx, &person, "You have a notice to answer by "+dayText(due), "/me")
	})
}

// ReplyToCase is the person's own answer, or HR writing down one given on paper.
func (s *Store) ReplyToCase(ctx context.Context, id uuid.UUID, text, actor string, own bool) error {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 20000 {
		return ErrBadInput
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var status, subject string
		err := tx.QueryRow(ctx, `SELECT dc.status, e.employee_no FROM erp_disciplinary_cases dc JOIN erp_employees e ON e.id = dc.employee_id
			WHERE dc.id = $1 AND dc.notice_on IS NOT NULL FOR UPDATE OF dc`, id).Scan(&status, &subject)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && own && !sameNo(subject, actor)) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE erp_disciplinary_cases SET reply_text = $2, replied_on = $3, updated_at = NOW()
			WHERE id = $1 AND replied_on IS NULL AND decided_on IS NULL`, id, text, todayHR())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("there is already a reply, or the case is decided")
		}
		_, err = tx.Exec(ctx, `INSERT INTO erp_disciplinary_events (case_id, from_status, to_status, note, actor_employee_no)
			VALUES ($1, $2, $2, 'Reply received', $3)`, id, status, actor)
		return err
	})
}

// MyCases is what somebody was told about cases on them: the notice, and the
// decision. Nothing else about the case.
func (s *Store) MyCases(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `
		SELECT dc.id, dc.case_no, dc.notice_text, dc.notice_on, dc.reply_due_on, dc.reply_text, dc.replied_on, dc.hearing_on,
		       CASE WHEN dc.decided_on IS NULL THEN '' ELSE dc.outcome END AS outcome, dc.decided_on
		FROM erp_disciplinary_cases dc JOIN erp_employees e ON e.id = dc.employee_id
		WHERE e.employee_no = $1 AND dc.notice_on IS NOT NULL ORDER BY dc.notice_on DESC`, employeeNo)
}

// ---------------------------------------------------------------------------
// Suspension
// ---------------------------------------------------------------------------

// suspendedOn is whether somebody is suspended on any day from one to another.
func suspendedOn(ctx context.Context, q querier, employeeID uuid.UUID, from, to time.Time) (bool, error) {
	var yes bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_suspensions WHERE employee_id = $1 AND outcome <> 'cancelled'
		AND starts_on <= $3 AND ends_on >= $2 AND (returned_on IS NULL OR returned_on > $2))`, employeeID, from, to).Scan(&yes)
	return yes, err
}

func (s *Store) IsSuspended(ctx context.Context, employeeNo string) (bool, error) {
	p, err := findStaffer(ctx, s.pool, employeeNo)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return suspendedOn(ctx, s.pool, *p.id, todayHR(), todayHR())
}

type SuspendInput struct {
	StartsOn   string `json:"starts_on"`
	EndsOn     string `json:"ends_on"`
	PayPercent int    `json:"pay_percent"`
	Reason     string `json:"reason"`
}

func (s *Store) Suspend(ctx context.Context, caseID uuid.UUID, in SuspendInput, actor string) error {
	from, err := parseDay(in.StartsOn)
	if err != nil {
		return err
	}
	to, err := parseDay(in.EndsOn)
	if err != nil {
		return err
	}
	in.Reason = strings.TrimSpace(in.Reason)
	switch {
	case in.PayPercent != 50 && in.PayPercent != 100:
		return ErrBadInput
	case in.Reason == "":
		return refuse("say why, in words the person will read")
	case from.Before(todayHR()):
		return refuse("a suspension starts today or later")
	case to.Before(from):
		return refuse("the last day is before the first")
	case to.Sub(from) >= 28*24*time.Hour:
		return refuse("a suspension can last four weeks at most")
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var person uuid.UUID
		var name string
		var manager *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT e.id, TRIM(e.first_name || ' ' || e.last_name), e.manager_id FROM erp_disciplinary_cases dc
			JOIN erp_employees e ON e.id = dc.employee_id
			WHERE dc.id = $1 AND dc.decided_on IS NULL AND dc.status NOT IN ('closed', 'dismissed') AND e.status <> 'terminated'`, caseID).
			Scan(&person, &name, &manager)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("a suspension needs a case that is still open")
		}
		if err != nil {
			return err
		}
		var ranOut *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(ends_on) FROM erp_suspensions WHERE employee_id = $1 AND outcome = '' AND ends_on < $2`, person, todayHR()).Scan(&ranOut); err != nil {
			return err
		}
		if ranOut != nil {
			// Ending it decides pay for the time away, so a person does it.
			return refuse("%s's last suspension ran out on %s and was never ended; end it first", name, dayText(*ranOut))
		}
		tag, err := tx.Exec(ctx, `INSERT INTO erp_suspensions (case_id, employee_id, starts_on, ends_on, pay_percent, reason, set_by_employee_no)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`, caseID, person, from, to, in.PayPercent, in.Reason, actor)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("%s is already suspended", name)
		}
		if err := notice(ctx, tx, &person, "You are suspended from "+dayText(from)+" to "+dayText(to), "/me"); err != nil {
			return err
		}
		return notice(ctx, tx, manager, name+" will be away from "+dayText(from)+". Please arrange cover", "/roster")
	})
}

func (s *Store) SuspensionCase(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	var caseID uuid.UUID
	err := s.pool.QueryRow(ctx, `SELECT case_id FROM erp_suspensions WHERE id = $1`, id).Scan(&caseID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return caseID, err
}

type EndSuspensionInput struct {
	// Cleared means the inquiry found nothing: the pay held back is owed.
	Cleared    bool   `json:"cleared"`
	ReturnedOn string `json:"returned_on"`
	BackPay    bool   `json:"back_pay"`
}

func (s *Store) EndSuspension(ctx context.Context, id uuid.UUID, in EndSuspensionInput, actor string) error {
	today := todayHR()
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var person uuid.UUID
		var from time.Time
		err := tx.QueryRow(ctx, `SELECT employee_id, starts_on FROM erp_suspensions WHERE id = $1 AND outcome = '' FOR UPDATE`, id).Scan(&person, &from)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("this suspension has already ended")
		}
		if err != nil {
			return err
		}
		outcome, back := "after_decision", today
		if in.Cleared {
			outcome = "cleared"
		}
		if from.After(today) {
			outcome, back = "cancelled", from
		} else if in.ReturnedOn != "" {
			if back, err = parseDay(in.ReturnedOn); err != nil {
				return err
			}
			if back.Before(from) {
				return refuse("the day back is before the suspension started")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_suspensions SET outcome = $2, returned_on = $3, back_pay = $4, updated_at = NOW() WHERE id = $1`,
			id, outcome, back, in.BackPay); err != nil {
			return err
		}
		return notice(ctx, tx, &person, "Your suspension has ended. You are back at work on "+dayText(back), "/me")
	})
}

// ListSuspensions leaves out the reader's own, like the cases themselves.
// pay_held is salary kept back so far, for who may see pay.
func (s *Store) ListSuspensions(ctx context.Context, d Desk, seesAll bool) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `
		SELECT sp.id, sp.case_id, dc.case_no, e.employee_no, TRIM(e.first_name || ' ' || e.last_name) AS name, sp.starts_on, sp.ends_on,
		       sp.pay_percent, sp.reason, sp.returned_on, sp.outcome, sp.back_pay, dc.decided_on IS NOT NULL AS decided,
		       CASE WHEN $2 AND sp.pay_percent = 50 AND sp.outcome <> 'cancelled' THEN (
		         SELECT ROUND(c.monthly_gross / NULLIF(c.working_days_per_month, 0) * 0.5 * (
		           SELECT COUNT(*) FROM generate_series(sp.starts_on, LEAST(sp.ends_on, COALESCE(sp.returned_on - 1, sp.ends_on), $3::date), '1 day') g(day)
		           WHERE EXTRACT(ISODOW FROM g.day) < 6))
		         FROM erp_employee_compensation c WHERE c.employee_id = e.id AND c.effective_from <= sp.starts_on
		         ORDER BY c.effective_from DESC LIMIT 1) END AS pay_held
		FROM erp_suspensions sp JOIN erp_employees e ON e.id = sp.employee_id JOIN erp_disciplinary_cases dc ON dc.id = sp.case_id
		WHERE e.employee_no <> $1 AND ($4 OR e.employee_no = ANY($5)) ORDER BY sp.starts_on DESC`,
		d.EmployeeNo, d.Pay, todayHR(), seesAll, d.Team)
}

func (s *Store) MySuspension(ctx context.Context, employeeNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT sp.starts_on, sp.ends_on, sp.pay_percent, sp.reason FROM erp_suspensions sp
		JOIN erp_employees e ON e.id = sp.employee_id WHERE e.employee_no = $1 AND sp.outcome = '' AND sp.ends_on >= $2`, employeeNo, todayHR())
}

// ---------------------------------------------------------------------------
// Dismissal
// ---------------------------------------------------------------------------

type DismissInput struct {
	Summary     bool   `json:"summary"`
	Ground      string `json:"ground"`
	LastDay     string `json:"last_day"`
	PayNotice   bool   `json:"pay_notice"`
	DoNotRehire bool   `json:"do_not_rehire"`
	// SuccessorNo takes over the person's reports if the approver names nobody.
	SuccessorNo string `json:"successor_employee_no"`
}

// NoticePeriod is the least notice owed for the time somebody has worked here
// (Employment Act 2006, section 58), as the first day that respects it.
func NoticePeriod(from, hired time.Time) time.Time {
	switch {
	case from.Before(hired.AddDate(0, 6, 0)):
		return from
	case from.Before(hired.AddDate(1, 0, 0)):
		return from.AddDate(0, 0, 14)
	case from.Before(hired.AddDate(5, 0, 0)):
		return from.AddDate(0, 1, 0)
	case from.Before(hired.AddDate(10, 0, 0)):
		return from.AddDate(0, 2, 0)
	}
	return from.AddDate(0, 3, 0)
}

func (s *Store) ProposeDismissal(ctx context.Context, caseID uuid.UUID, in DismissInput, actor string) error {
	day, err := parseDay(in.LastDay)
	if err != nil {
		return err
	}
	in.Ground = strings.TrimSpace(in.Ground)
	if in.Ground == "" || actor == "" {
		return ErrBadInput
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var no, outcome string
		err := tx.QueryRow(ctx, `SELECT e.employee_no, dc.outcome FROM erp_disciplinary_cases dc JOIN erp_employees e ON e.id = dc.employee_id
			WHERE dc.id = $1 AND dc.decided_on IS NOT NULL AND dc.status IN ('decided', 'closed')`, caseID).Scan(&no, &outcome)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && outcome != "dismissal") {
			return refuse("the case has to be decided as a dismissal first")
		}
		if err != nil {
			return err
		}
		p, err := findStaffer(ctx, tx, no)
		if err != nil {
			return err
		}
		today := todayHR()
		if p.status == "terminated" {
			return refuse("%s has already left", p.name)
		}
		if day.Before(today) {
			return refuse("the last day has passed")
		}
		in.SuccessorNo = strings.TrimSpace(in.SuccessorNo)
		if in.SuccessorNo != "" {
			if sameNo(in.SuccessorNo, no) {
				return refuse("somebody else has to take over their reports")
			}
			next, err := findStaffer(ctx, tx, in.SuccessorNo)
			if err != nil {
				return err
			}
			if next.status == "terminated" {
				return refuse("%s has left", next.name)
			}
			in.SuccessorNo = next.no
		}
		if !in.Summary && !in.PayNotice && p.hiredOn != nil {
			if least := NoticePeriod(today, *p.hiredOn); day.Before(least) {
				return refuse("their notice runs to %s; choose a later last day, or pay the notice", dayText(least))
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO erp_dismissals (case_id, summary, ground, last_day, pay_notice, do_not_rehire, proposed_by_employee_no, successor_employee_no)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING`, caseID, in.Summary, in.Ground, day, in.PayNotice && !in.Summary, in.DoNotRehire, actor, in.SuccessorNo)
		if err == nil && tag.RowsAffected() == 0 {
			return refuse("this dismissal has already been proposed")
		}
		return err
	})
}

// DecideDismissal approves it, which sets the last day, or sends it back. The
// person it is about and whoever proposed it cannot be the one to decide.
// successor names who takes over the person's reports when their own
// manager cannot (none, or gone); empty lets their manager take over.
func (s *Store) DecideDismissal(ctx context.Context, id uuid.UUID, approve bool, note, successor, actor string) error {
	note = strings.TrimSpace(note)
	if actor == "" {
		return ErrForbidden
	}
	if !approve && note == "" {
		return refuse("say what is missing")
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var no, proposedBy, proposedSuccessor string
		var summary, payNotice, noRehire bool
		var lastDay time.Time
		var hired *time.Time
		err := tx.QueryRow(ctx, `SELECT e.employee_no, ds.proposed_by_employee_no, ds.summary, ds.pay_notice, ds.do_not_rehire, ds.last_day, e.hire_date, ds.successor_employee_no
			FROM erp_dismissals ds JOIN erp_disciplinary_cases dc ON dc.id = ds.case_id JOIN erp_employees e ON e.id = dc.employee_id
			WHERE ds.id = $1 AND ds.status = 'proposed' FOR UPDATE OF ds`, id).Scan(&no, &proposedBy, &summary, &payNotice, &noRehire, &lastDay, &hired, &proposedSuccessor)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("this dismissal is not waiting for a decision")
		}
		if err != nil {
			return err
		}
		if sameNo(no, actor) {
			return ErrNotFound
		}
		if sameNo(proposedBy, actor) {
			return refuse("somebody other than who proposed it has to decide")
		}
		status := "returned"
		if approve {
			status = "approved"
			if lastDay.Before(todayHR()) {
				return refuse("the last day has passed; send it back for a new one")
			}
			// Notice runs from when the person is told, which is now, not
			// from when the dismissal was proposed.
			if !summary && !payNotice && hired != nil {
				if least := NoticePeriod(todayHR(), *hired); lastDay.Before(least) {
					return refuse("told today, their notice runs to %s; send it back for a later last day or paid notice", dayText(least))
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_dismissals SET status = $2, decided_by_employee_no = $3, decision_note = $4, decided_on = $5, updated_at = NOW()
			WHERE id = $1`, id, status, actor, note, todayHR()); err != nil {
			return err
		}
		if !approve {
			return nil
		}
		if strings.TrimSpace(successor) == "" {
			successor = proposedSuccessor
		}
		return s.planExit(ctx, tx, no, ExitInput{LastDay: lastDay.Format(dayLayout), Reason: "Dismissal", PayNotice: payNotice, DoNotRehire: noRehire, SuccessorNo: successor}, actor)
	})
	if err != nil {
		return err
	}
	return s.ApplyExits(ctx)
}

func (s *Store) ListDismissals(ctx context.Context, viewerNo string) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `
		SELECT ds.id, ds.case_id, dc.case_no, e.employee_no, TRIM(e.first_name || ' ' || e.last_name) AS name, ds.summary, ds.ground,
		       ds.last_day, ds.pay_notice, ds.do_not_rehire, ds.status, ds.decision_note, ds.decided_on, ds.created_at,
		       COALESCE(TRIM(pb.first_name || ' ' || pb.last_name), '') AS proposed_by, ds.proposed_by_employee_no = $1 AS proposed_by_me,
		       ds.successor_employee_no, COALESCE(TRIM(sx.first_name || ' ' || sx.last_name), '') AS successor
		FROM erp_dismissals ds JOIN erp_disciplinary_cases dc ON dc.id = ds.case_id JOIN erp_employees e ON e.id = dc.employee_id
		LEFT JOIN erp_employees pb ON pb.employee_no = ds.proposed_by_employee_no
		LEFT JOIN erp_employees sx ON sx.employee_no = NULLIF(ds.successor_employee_no, '')
		WHERE e.employee_no <> $1 ORDER BY ds.created_at DESC`, viewerNo)
}
