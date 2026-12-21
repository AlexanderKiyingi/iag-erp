package store

import (
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrBadInput = errors.New("bad input")

	// ErrInsufficientLeave means the request costs more days than the employee
	// has left. Distinct from ErrBadInput so the caller can say which it was:
	// "you have 3 days left" is actionable, "invalid input" is not.
	ErrInsufficientLeave = errors.New("insufficient leave balance")

	// ErrNoWorkingDays means the requested range contains no working day.
	ErrNoWorkingDays = errors.New("range contains no working days")

	// ErrSchemaBehind means the running code accepts something the database
	// still rejects — a pending migration, not bad input from the caller.
	//
	// Code and schema deploy at different moments: the binary lands when the
	// service restarts, a migration when it runs. In the window between, a
	// widened allowlist in Go meets the old CHECK constraint, reads succeed and
	// writes fail. Without its own error that surfaces as the raw Postgres
	// message — table name, constraint name and SQLSTATE — handed to an API
	// client who can do nothing with it.
	ErrSchemaBehind = errors.New("database schema is behind the running code")

	// ErrForbidden means the caller may use the endpoint but not on this record
	// — someone else's employee, leave or pay. Distinct from a missing
	// permission, which the middleware rejects before the store is reached.
	ErrForbidden = errors.New("forbidden")
)

type Store struct {
	pool            *pgxpool.Pool
	events          EventPublisher
	rosterChanged   func()
	workWeek        WorkWeek
	leaveCheckBasis string
	// loc is the timezone work dates are taken in. Nil means Africa/Kampala.
	loc *time.Location
}

// SetLocation sets the timezone work dates are taken in. A punch at 01:00 in
// Kampala belongs to that local date, not to UTC's previous day.
func (s *Store) SetLocation(loc *time.Location) {
	if loc != nil {
		s.loc = loc
	}
}

// kampala is UTC+3 with no daylight saving. The fixed zone is the fallback
// when the tz database is missing from the container image.
var kampala = func() *time.Location {
	if l, err := time.LoadLocation("Africa/Kampala"); err == nil {
		return l
	}
	return time.FixedZone("EAT", 3*60*60)
}()

func (s *Store) location() *time.Location {
	if s.loc != nil {
		return s.loc
	}
	return kampala
}

// localWorkDate is the calendar date of t in the work timezone.
func (s *Store) localWorkDate(t time.Time) string {
	return t.In(s.location()).Format("2006-01-02")
}

// SetLeaveCheckBasis selects which balance a new leave request is checked
// against: the year's entitlement, or what has accrued by the request date.
// Called once at boot; an unrecognised value keeps the entitlement default.
func (s *Store) SetLeaveCheckBasis(basis string) {
	if basis == LeaveBasisAccrual || basis == LeaveBasisEntitlement {
		s.leaveCheckBasis = basis
	}
}

// LeaveCheckBasis is the policy in force.
func (s *Store) LeaveCheckBasis() string {
	if s.leaveCheckBasis == "" {
		return LeaveBasisEntitlement
	}
	return s.leaveCheckBasis
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}
