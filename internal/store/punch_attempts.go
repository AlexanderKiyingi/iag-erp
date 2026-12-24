package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PunchAttempt is one clock-in or clock-out that reached this service, kept or
// refused. Rows are never edited (the table refuses it).
type PunchAttempt struct {
	ID             uuid.UUID `json:"id"`
	EmployeeNo     string    `json:"employee_no"`
	EmployeeName   string    `json:"employee_name"`
	Kind           string    `json:"kind"`
	Accepted       bool      `json:"accepted"`
	Verification   string    `json:"verification"`
	DecidedBy      string    `json:"decided_by"`
	Reason         string    `json:"reason"`
	ZoneName       string    `json:"zone_name"`
	ZoneKind       string    `json:"zone_kind"`
	DistanceM      *int      `json:"distance_m,omitempty"`
	Latitude       *float64  `json:"latitude,omitempty"`
	Longitude      *float64  `json:"longitude,omitempty"`
	AccuracyM      *float64  `json:"accuracy_m,omitempty"`
	WifiBSSID      string    `json:"wifi_bssid"`
	OverrideReason string    `json:"override_reason"`
	OverriddenBy   string    `json:"overridden_by"`
	TerminalID     string    `json:"terminal_id"`
	RecordedBy     string    `json:"recorded_by"`
	CreatedAt      time.Time `json:"created_at"`
}

const punchAttemptColumns = `p.id, p.employee_no,
	COALESCE(NULLIF(TRIM(e.first_name || ' ' || e.last_name), ''), p.employee_no),
	p.kind, p.accepted, p.verification, p.decided_by, p.reason, p.zone_name, p.zone_kind,
	p.distance_m, p.latitude::float8, p.longitude::float8, p.accuracy_m::float8, p.wifi_bssid,
	p.override_reason, p.overridden_by, p.terminal_id, p.recorded_by, p.created_at`

// RecordPunchAttempt writes one attempt.
func (s *Store) RecordPunchAttempt(ctx context.Context, in PunchAttempt) (*PunchAttempt, error) {
	if in.DecidedBy == "" {
		in.DecidedBy = "service"
	}
	if in.Verification == "" {
		in.Verification = "Unchecked"
	}
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		INSERT INTO erp_punch_attempts (employee_no, kind, accepted, verification, decided_by, reason,
			zone_name, zone_kind, distance_m, latitude, longitude, accuracy_m, wifi_bssid,
			override_reason, overridden_by, terminal_id, recorded_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
		RETURNING id`,
		in.EmployeeNo, in.Kind, in.Accepted, in.Verification, in.DecidedBy, in.Reason,
		in.ZoneName, in.ZoneKind, in.DistanceM, in.Latitude, in.Longitude, in.AccuracyM,
		strings.TrimSpace(in.WifiBSSID), strings.TrimSpace(in.OverrideReason), in.OverriddenBy,
		strings.TrimSpace(in.TerminalID), in.RecordedBy).Scan(&id)
	if err != nil {
		return nil, err
	}
	row := s.pool.QueryRow(ctx, `SELECT `+punchAttemptColumns+`
		FROM erp_punch_attempts p LEFT JOIN erp_employees e ON e.employee_no = p.employee_no
		WHERE p.id = $1`, id)
	return scanPunchAttempt(row)
}

type rowScanner interface{ Scan(dest ...any) error }

func scanPunchAttempt(row rowScanner) (*PunchAttempt, error) {
	var p PunchAttempt
	if err := row.Scan(&p.ID, &p.EmployeeNo, &p.EmployeeName, &p.Kind, &p.Accepted, &p.Verification,
		&p.DecidedBy, &p.Reason, &p.ZoneName, &p.ZoneKind, &p.DistanceM, &p.Latitude, &p.Longitude,
		&p.AccuracyM, &p.WifiBSSID, &p.OverrideReason, &p.OverriddenBy, &p.TerminalID,
		&p.RecordedBy, &p.CreatedAt); err != nil {
		return nil, err
	}
	return &p, nil
}

// ListPunchAttemptsFilter narrows the attempts HR reads.
type ListPunchAttemptsFilter struct {
	EmployeeNo string
	// Refused only, when true.
	RefusedOnly bool
	From, To    string // YYYY-MM-DD, inclusive
	Limit       int
	Offset      int
	// RestrictToEmployeeNos, when non-nil, keeps only these people.
	RestrictToEmployeeNos []string
}

// ListPunchAttempts lists attempts, newest first.
func (s *Store) ListPunchAttempts(ctx context.Context, f ListPunchAttemptsFilter) ([]PunchAttempt, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 200
	}
	q := `SELECT ` + punchAttemptColumns + `
		FROM erp_punch_attempts p LEFT JOIN erp_employees e ON e.employee_no = p.employee_no
		WHERE ($1 = '' OR p.employee_no = $1)
		  AND (NOT $2 OR NOT p.accepted)
		  AND ($3 = '' OR p.created_at >= $3::date)
		  AND ($4 = '' OR p.created_at < $4::date + 1)
		  AND ($5::text[] IS NULL OR p.employee_no = ANY($5))
		ORDER BY p.created_at DESC
		LIMIT $6 OFFSET $7`
	var restrict []string
	if f.RestrictToEmployeeNos != nil {
		restrict = append([]string{}, f.RestrictToEmployeeNos...)
	}
	rows, err := s.pool.Query(ctx, q, strings.TrimSpace(f.EmployeeNo), f.RefusedOnly,
		strings.TrimSpace(f.From), strings.TrimSpace(f.To), restrict, f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PunchAttempt{}
	for rows.Next() {
		p, err := scanPunchAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// PunchPlace is the site and route a person's staff record names, for the
// location check. Empty when none is set.
func (s *Store) PunchPlace(ctx context.Context, employeeNo string) (site, route string, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(TRIM(attrs->>'site'), ''), NULLIF(TRIM(attrs->>'workLocation'), ''), ''),
		       COALESCE(TRIM(attrs->>'routeGeofence'), '')
		FROM erp_employees WHERE employee_no = $1`, employeeNo).Scan(&site, &route)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return site, route, err
}
