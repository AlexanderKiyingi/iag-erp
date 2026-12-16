package store

import (
	"context"
	"strings"
)

// RosterStatuses are the statuses that count as "working here" for the
// platform's employee group: on leave and on probation are still staff;
// suspended and terminated people are not.
var RosterStatuses = []string{"active", "on_leave", "probation"}

// RosterIdentities is HR's working roster as auth knows people: platform user
// ids where HR has linked one, emails otherwise (and as well).
type RosterIdentities struct {
	UserIDs []string
	Emails  []string
	// People counts the employees on the roster, with or without an identity.
	People int
	// WithoutIdentity counts employees with neither a linked login nor an
	// email; auth cannot match them.
	WithoutIdentity int
}

// EmployeeRosterIdentities lists everyone HR has working now — every
// employment type, consultants included — for the platform employee group.
//
// Consultants are HR's people (migration 027): they belong on it. Contract
// Manager's contractors are not HR records and never appear here.
func (s *Store) EmployeeRosterIdentities(ctx context.Context) (RosterIdentities, error) {
	var out RosterIdentities
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(user_id::text, ''), lower(btrim(COALESCE(email, '')))
		FROM erp_employees
		WHERE status = ANY($1)
	`, RosterStatuses)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	seenEmail := map[string]bool{}
	for rows.Next() {
		var userID, email string
		if err := rows.Scan(&userID, &email); err != nil {
			return out, err
		}
		out.People++
		if userID == "" && email == "" {
			out.WithoutIdentity++
			continue
		}
		if userID != "" {
			out.UserIDs = append(out.UserIDs, userID)
		}
		if email != "" && strings.Contains(email, "@") && !seenEmail[email] {
			seenEmail[email] = true
			out.Emails = append(out.Emails, email)
		}
	}
	return out, rows.Err()
}

// SetRosterChangedHook registers fn to run after an employee is created or
// updated, so the platform employee group can be re-synced promptly. fn must
// not block.
func (s *Store) SetRosterChangedHook(fn func()) { s.rosterChanged = fn }

func (s *Store) notifyRosterChanged() {
	if s != nil && s.rosterChanged != nil {
		s.rosterChanged()
	}
}
