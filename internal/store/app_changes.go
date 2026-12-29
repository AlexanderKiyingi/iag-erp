package store

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// AppChange is one change made in another IAG app: who, what, when.
type AppChange struct {
	ID          int64     `json:"id"`
	LoggedAt    time.Time `json:"logged_at"`
	UserID      string    `json:"user_id"`
	UserName    string    `json:"user_name"`
	UserEmail   string    `json:"user_email"`
	Action      string    `json:"action"`
	Module      string    `json:"module"`
	Entity      string    `json:"entity"`
	RecordLabel string    `json:"record_label"`
	Details     string    `json:"details"`
}

// AddAppChanges writes the changes one person made in one app.
func (s *Store) AddAppChanges(ctx context.Context, app string, changes []AppChange) error {
	batch := &pgx.Batch{}
	for _, c := range changes {
		batch.Queue(`
			INSERT INTO erp_app_changes (app, user_id, user_name, user_email, action, module, entity, record_label, details)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			app, c.UserID, c.UserName, c.UserEmail, c.Action, c.Module, c.Entity, c.RecordLabel, c.Details)
	}
	return s.pool.SendBatch(ctx, batch).Close()
}

// AppChangeFilter narrows a read. App is required; OnlyUserID holds the caller
// to their own rows.
type AppChangeFilter struct {
	App, OnlyUserID              string
	Search, User, Module, Action string
	From, To                     time.Time // zero is open; To is exclusive
	Limit                        int
}

// ListAppChanges lists one app's changes, newest first.
func (s *Store) ListAppChanges(ctx context.Context, f AppChangeFilter) ([]AppChange, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 200
	}
	at := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, logged_at, user_id, user_name, user_email, action, module, entity, record_label, details
		FROM erp_app_changes
		WHERE app = $1
		  AND ($2 = '' OR user_id = $2)
		  AND ($3 = '' OR concat_ws(' ', user_name, user_email, action, module, entity, record_label, details) ILIKE $3)
		  AND ($4 = '' OR user_name ILIKE $4 OR user_email ILIKE $4 OR user_id = $5)
		  AND ($6 = '' OR module ILIKE $6 OR entity ILIKE $6)
		  AND ($7 = '' OR action ILIKE $7)
		  AND ($8::timestamptz IS NULL OR logged_at >= $8)
		  AND ($9::timestamptz IS NULL OR logged_at < $9)
		ORDER BY logged_at DESC, id DESC
		LIMIT $10`,
		f.App, f.OnlyUserID, like(f.Search), like(f.User), strings.TrimSpace(f.User),
		like(f.Module), like(f.Action), at(f.From), at(f.To), f.Limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AppChange, error) {
		var c AppChange
		err := r.Scan(&c.ID, &c.LoggedAt, &c.UserID, &c.UserName, &c.UserEmail,
			&c.Action, &c.Module, &c.Entity, &c.RecordLabel, &c.Details)
		return c, err
	})
	if out == nil {
		out = []AppChange{}
	}
	return out, err
}

// like is a contains pattern, or "" for no filter.
func like(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return ""
	}
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}
