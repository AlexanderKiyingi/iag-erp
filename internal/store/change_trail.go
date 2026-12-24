package store

import (
	"context"
	"strings"
	"time"
)

// ChangeTrailEntry is one change made through this service: who, what, when.
// Written by the service after the change succeeds; never edited.
type ChangeTrailEntry struct {
	ID          int64     `json:"id"`
	LoggedAt    time.Time `json:"logged_at"`
	UserName    string    `json:"user_name"`
	UserEmail   string    `json:"user_email"`
	EmployeeNo  string    `json:"employee_no"`
	Action      string    `json:"action"`
	Area        string    `json:"area"`
	RecordLabel string    `json:"record_label"`
	Method      string    `json:"method"`
	Route       string    `json:"route"`
	StatusCode  int       `json:"status_code"`
}

// RecordChange writes one entry.
func (s *Store) RecordChange(ctx context.Context, e ChangeTrailEntry) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO erp_change_trail (user_name, user_email, employee_no, action, area,
			record_label, method, route, status_code)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		e.UserName, e.UserEmail, e.EmployeeNo, e.Action, e.Area, e.RecordLabel,
		e.Method, e.Route, e.StatusCode)
	return err
}

// ListChangeTrailFilter narrows what the Audit trail page reads.
type ListChangeTrailFilter struct {
	Search string
	From   string // YYYY-MM-DD, inclusive
	To     string
	Limit  int
	Offset int
}

// ListChangeTrail lists entries, newest first.
func (s *Store) ListChangeTrail(ctx context.Context, f ListChangeTrailFilter) ([]ChangeTrailEntry, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 200
	}
	search := strings.TrimSpace(f.Search)
	if search != "" {
		search = "%" + search + "%"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, logged_at, user_name, user_email, employee_no, action, area,
		       record_label, method, route, status_code
		FROM erp_change_trail
		WHERE ($1 = '' OR user_name ILIKE $1 OR user_email ILIKE $1 OR area ILIKE $1
		       OR record_label ILIKE $1 OR action ILIKE $1)
		  AND ($2 = '' OR logged_at >= $2::date)
		  AND ($3 = '' OR logged_at < $3::date + 1)
		ORDER BY logged_at DESC, id DESC
		LIMIT $4 OFFSET $5`,
		search, strings.TrimSpace(f.From), strings.TrimSpace(f.To), f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChangeTrailEntry{}
	for rows.Next() {
		var e ChangeTrailEntry
		if err := rows.Scan(&e.ID, &e.LoggedAt, &e.UserName, &e.UserEmail, &e.EmployeeNo,
			&e.Action, &e.Area, &e.RecordLabel, &e.Method, &e.Route, &e.StatusCode); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
