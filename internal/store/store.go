package store

import (
	"errors"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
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
	pool          *pgxpool.Pool
	events        EventPublisher
	rosterChanged func()
	// The four policies below can change while the service runs (HR changes
	// them in the HR app's Settings), so they are swapped atomically.
	workWeek        atomic.Pointer[WorkWeek]
	leaveCheckBasis atomic.Pointer[string]
	hrDepartment    atomic.Pointer[string]
	// staffPaymentsInFinance: Finance pays staff money, not HR's Pay desk.
	staffPaymentsInFinance atomic.Bool
	// chains holds the payroll and leave desk lists when APPROVAL_CHAINS_FROM_DB
	// is on; nil keeps the desks in code. See approval_chain_store.go.
	chains *chainstore.Store
}

func loadText(p *atomic.Pointer[string]) string {
	if v := p.Load(); v != nil {
		return *v
	}
	return ""
}

// SetHRDepartment names the department whose people are HR, for the notes
// celebrations send HR. Empty is "HR".
func (s *Store) SetHRDepartment(code string) { s.hrDepartment.Store(&code) }

// SetLeaveCheckBasis selects which balance a new leave request is checked
// against: the year's entitlement, or what has accrued by the request date.
// An unrecognised value keeps the policy in force.
func (s *Store) SetLeaveCheckBasis(basis string) {
	if basis == LeaveBasisAccrual || basis == LeaveBasisEntitlement {
		s.leaveCheckBasis.Store(&basis)
	}
}

// LeaveCheckBasis is the policy in force.
func (s *Store) LeaveCheckBasis() string {
	if v := loadText(&s.leaveCheckBasis); v != "" {
		return v
	}
	return LeaveBasisEntitlement
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}
