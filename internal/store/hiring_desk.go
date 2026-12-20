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

// Interviews and the offer, on the tables migration 011 made for them, and
// putting a candidate back who was turned down by mistake.

func (s *Store) ApplicationDetail(ctx context.Context, id uuid.UUID, pay bool) (json.RawMessage, error) {
	return jsonRow(ctx, s.pool, `SELECT c.full_name AS name, COALESCE(c.email, '') AS email, COALESCE(c.phone, '') AS phone,
		(SELECT COALESCE(json_agg(i ORDER BY i.scheduled_at), '[]') FROM (
		   SELECT iv.id, iv.scheduled_at, iv.mode, iv.outcome, iv.score, iv.notes,
		          COALESCE(TRIM(e.first_name || ' ' || e.last_name), '') AS interviewer
		   FROM erp_interviews iv LEFT JOIN erp_employees e ON e.id = iv.interviewer_employee_id WHERE iv.application_id = ap.id) i) AS interviews,
		(SELECT row_to_json(o) FROM (SELECT CASE WHEN $2 THEN monthly_gross END AS monthly_gross, currency, start_date, expires_on, status, created_at FROM erp_offers
		   WHERE application_id = ap.id AND status IN ('draft', 'sent', 'accepted')) o) AS offer,
		(SELECT COALESCE(json_agg(h ORDER BY h.created_at), '[]') FROM (
		   SELECT from_stage, to_stage, note, created_at FROM erp_application_events WHERE application_id = ap.id) h) AS history
		FROM erp_applications ap JOIN erp_candidates c ON c.id = ap.candidate_id WHERE ap.id = $1`, id, pay)
}

type InterviewInput struct {
	ScheduledAt string `json:"scheduled_at"`
	Mode        string `json:"mode"`
	Interviewer string `json:"interviewer_employee_no"`
}

func (s *Store) ScheduleInterview(ctx context.Context, applicationID uuid.UUID, in InterviewInput) error {
	at, err := time.Parse(time.RFC3339, in.ScheduledAt)
	if err != nil || !oneOf(in.Mode, "in_person", "phone", "video", "panel") {
		return ErrBadInput
	}
	app, err := s.GetApplication(ctx, applicationID)
	if err != nil {
		return err
	}
	if !oneOf(app.Stage, "applied", "screening", "interview", "offer") {
		return refuse("%s is no longer being considered", app.CandidateName)
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var who *uuid.UUID
		if in.Interviewer != "" {
			p, err := findStaffer(ctx, tx, in.Interviewer)
			if err != nil {
				return err
			}
			who = p.id
		}
		if _, err := tx.Exec(ctx, `INSERT INTO erp_interviews (application_id, scheduled_at, interviewer_employee_id, mode) VALUES ($1, $2, $3, $4)`,
			applicationID, at, who, in.Mode); err != nil {
			return err
		}
		return notice(ctx, tx, who, "You interview "+app.CandidateName+" on "+at.In(hrZone).Format("2 Jan 2006 at 15:04"), "/recruitment?view=job-applications")
	})
}

func (s *Store) ScoreInterview(ctx context.Context, id uuid.UUID, outcome string, score float64, notes string) error {
	if !oneOf(outcome, "pass", "fail", "no_show", "cancelled") || score < 0 || score > 5 {
		return ErrBadInput
	}
	tag, err := s.pool.Exec(ctx, `UPDATE erp_interviews SET outcome = $2, score = NULLIF($3::numeric, 0), notes = $4, updated_at = NOW() WHERE id = $1`,
		id, outcome, score, strings.TrimSpace(notes))
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

type OfferInput struct {
	MonthlyGross float64 `json:"monthly_gross"`
	StartDate    string  `json:"start_date"`
	ExpiresOn    string  `json:"expires_on"`
}

// SaveOffer makes the offer, or changes the one that has not been answered.
func (s *Store) SaveOffer(ctx context.Context, applicationID uuid.UUID, in OfferInput) error {
	if in.MonthlyGross <= 0 {
		return refuse("enter the monthly pay offered")
	}
	start, err := optionalDate(in.StartDate)
	if err != nil {
		return err
	}
	expires, err := optionalDate(in.ExpiresOn)
	if err != nil {
		return err
	}
	app, err := s.GetApplication(ctx, applicationID)
	if err != nil {
		return err
	}
	if app.Stage != "offer" {
		return refuse("move %s to Offer first", app.CandidateName)
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO erp_offers (application_id, monthly_gross, start_date, expires_on) VALUES ($1, $2, $3, $4)
		ON CONFLICT (application_id) WHERE status IN ('draft', 'sent', 'accepted')
		DO UPDATE SET monthly_gross = EXCLUDED.monthly_gross, start_date = EXCLUDED.start_date, expires_on = EXCLUDED.expires_on, updated_at = NOW()`,
		applicationID, in.MonthlyGross, start, expires)
	return err
}

// RestoreApplication puts a candidate who was rejected or withdrew back in the
// stage they were in.
func (s *Store) RestoreApplication(ctx context.Context, id uuid.UUID, actor string) (*Application, error) {
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var now, back string
		err := tx.QueryRow(ctx, `SELECT ap.stage, ev.from_stage FROM erp_applications ap JOIN erp_application_events ev ON ev.application_id = ap.id AND ev.to_stage = ap.stage
			WHERE ap.id = $1 AND ap.stage IN ('rejected', 'withdrawn') AND ev.from_stage <> '' ORDER BY ev.created_at DESC LIMIT 1 FOR UPDATE OF ap`, id).Scan(&now, &back)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("this candidate is already on the board")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_applications SET stage = $2, stage_since = NOW(), rejection_reason = '', updated_at = NOW() WHERE id = $1`, id, back); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO erp_application_events (application_id, from_stage, to_stage, note, actor_employee_no)
			VALUES ($1, $2, $3, 'Put back on the board', $4)`, id, now, back, actor)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetApplication(ctx, id)
}
