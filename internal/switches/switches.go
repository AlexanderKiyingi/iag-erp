// Package switches keeps the HR service switches HR changes in the HR app's
// Settings: payroll on/off, record scope, the geofence, the work week, and the
// rest of the policy settings declared in handlers/settings.go.
//
// Each switch used to be only a Railway variable read at start-up. Now a value
// saved here wins; with nothing saved the variable (or the built-in default)
// applies, and Reset hands a switch back to it. Changes apply while the service
// runs: every copy re-reads the saved values every 30 seconds, and the copy
// that saved a change applies it at once.
//
// A critical switch going ON waits for a second person: Finance for payroll
// and staff money, the Director for record scope and the geofence. Nobody
// confirms their own change. Going OFF is the safe direction and applies at
// once; every critical change needs a reason.
package switches

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Kind string

const (
	Bool     Kind = "bool"
	Weekdays Kind = "weekdays" // ISO days 1 (Monday) to 7 (Sunday), comma-separated
	Choice   Kind = "choice"
	Code     Kind = "code" // a short upper-case code, e.g. a department code
	Duration Kind = "duration"
)

// Desk confirms a critical switch going ON.
type Desk string

const (
	Finance  Desk = "Finance"
	Director Desk = "Director"
)

// Def is a switch HR may change here.
type Def struct {
	Key      string
	Kind     Kind
	Critical bool
	Desk     Desk
	Choices  []string
	// Min and Max bound a Duration.
	Min, Max time.Duration
}

const (
	KeyPayroll        = "PAYROLL_ENABLED"
	KeyStaffPayments  = "STAFF_PAYMENTS_IN_FINANCE"
	KeyScope          = "HR_SCOPE_ENFORCED"
	KeyGeofence       = "CLOCK_GEOFENCE_ENFORCED"
	KeyWorkWeek       = "HR_WORK_WEEK"
	KeyLeaveBasis     = "HR_LEAVE_CHECK_BASIS"
	KeyHRDepartment   = "HR_BIRTHDAY_DEPARTMENT_CODE"
	KeyRosterSync     = "EMPLOYEE_GROUP_SYNC"
	KeyRosterInterval = "EMPLOYEE_GROUP_SYNC_INTERVAL"
)

// Editable are the switches HR may change. Everything else the service reads
// (addresses, the event bus, secrets) stays on Railway and is shown read-only.
var Editable = []Def{
	{Key: KeyPayroll, Kind: Bool, Critical: true, Desk: Finance},
	{Key: KeyStaffPayments, Kind: Bool, Critical: true, Desk: Finance},
	{Key: KeyScope, Kind: Bool, Critical: true, Desk: Director},
	{Key: KeyGeofence, Kind: Bool, Critical: true, Desk: Director},
	{Key: KeyWorkWeek, Kind: Weekdays},
	{Key: KeyLeaveBasis, Kind: Choice, Choices: []string{"entitlement", "accrual"}},
	{Key: KeyHRDepartment, Kind: Code},
	{Key: KeyRosterSync, Kind: Bool},
	{Key: KeyRosterInterval, Kind: Duration, Min: time.Minute, Max: 24 * time.Hour},
}

// Find is the definition of an editable switch.
func Find(key string) (Def, bool) {
	for _, d := range Editable {
		if d.Key == key {
			return d, true
		}
	}
	return Def{}, false
}

var (
	ErrUnknown   = errors.New("not a switch HR can change here")
	ErrRevision  = errors.New("the switch changed since it was read")
	ErrForbidden = errors.New("not permitted")
	ErrNotFound  = errors.New("not found")
)

// Refusal is a change refused for a reason the person can act on.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }

func refuse(format string, args ...any) error { return &Refusal{Reason: fmt.Sprintf(format, args...)} }

// Normalize checks a value for its switch and returns it in the stored form.
func (d Def) Normalize(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	switch d.Kind {
	case Bool:
		switch strings.ToLower(v) {
		case "true", "on", "yes":
			return "true", nil
		case "false", "off", "no":
			return "false", nil
		}
		return "", refuse("choose on or off")
	case Weekdays:
		seen := map[int]bool{}
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			n, err := strconv.Atoi(part)
			if err != nil || n < 1 || n > 7 {
				return "", refuse("the work week is days 1 (Monday) to 7 (Sunday)")
			}
			seen[n] = true
		}
		if len(seen) == 0 {
			return "", refuse("the work week needs at least one day")
		}
		days := make([]int, 0, len(seen))
		for n := range seen {
			days = append(days, n)
		}
		sort.Ints(days)
		out := make([]string, len(days))
		for i, n := range days {
			out[i] = strconv.Itoa(n)
		}
		return strings.Join(out, ","), nil
	case Choice:
		for _, c := range d.Choices {
			if strings.EqualFold(v, c) {
				return c, nil
			}
		}
		return "", refuse("choose one of: %s", strings.Join(d.Choices, ", "))
	case Code:
		v = strings.ToUpper(v)
		if v == "" || len(v) > 20 || strings.Trim(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
			return "", refuse("use a code of letters, digits, - or _ (at most 20)")
		}
		return v, nil
	case Duration:
		dur, err := time.ParseDuration(v)
		if err != nil {
			if n, nerr := strconv.Atoi(v); nerr == nil {
				dur, err = time.Duration(n)*time.Minute, nil
			}
		}
		if err != nil || dur < d.Min || (d.Max > 0 && dur > d.Max) {
			return "", refuse("use a time between %s and %s, e.g. 15m", d.Min, d.Max)
		}
		return dur.String(), nil
	}
	return "", refuse("this switch cannot be changed here")
}

// Saved is a value saved in the HR app.
type Saved struct {
	Value       string    `json:"value"`
	Revision    int64     `json:"revision"`
	SavedBy     string    `json:"-"`
	SavedByName string    `json:"saved_by"`
	Reason      string    `json:"reason"`
	SavedAt     time.Time `json:"saved_at"`
}

// Change is one change to a switch: applied, or waiting for a second person.
type Change struct {
	ID             uuid.UUID  `json:"id"`
	ChangeNo       string     `json:"change_no"`
	Key            string     `json:"key"`
	Action         string     `json:"action"`
	OldValue       string     `json:"old_value"`
	NewValue       *string    `json:"new_value"`
	Reason         string     `json:"reason"`
	Status         string     `json:"status"`
	ConfirmDesk    string     `json:"confirm_desk"`
	ProposedBy     string     `json:"-"`
	ProposedByName string     `json:"proposed_by"`
	ProposedByMe   bool       `json:"proposed_by_me"`
	DecidedByName  string     `json:"decided_by"`
	DecisionNote   string     `json:"decision_note"`
	DecidedAt      *time.Time `json:"decided_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

// Actor is who is changing or confirming: their sign-in and the desks they hold.
type Actor struct {
	ID, Name          string
	HR                bool
	Finance, Director bool
}

// Outcome is the result of a change: applied at once, or waiting.
type Outcome struct {
	Applied bool   `json:"applied"`
	Change  Change `json:"change"`
}

// Service keeps the saved values and applies them.
type Service struct {
	pool *pgxpool.Pool
	// base is what the service uses with nothing saved: the Railway variable
	// as the service parsed it, or the built-in default.
	base       map[string]string
	deployment map[string]bool

	mu     sync.RWMutex
	saved  map[string]Saved
	hooks  []func()
	loaded bool

	// payrollBlockers lists what has to be true before payroll may be
	// proposed ON; empty when ready.
	payrollBlockers func(ctx context.Context) ([]string, error)
}

// New starts from the values the service read at start-up. Nothing saved is
// loaded until Refresh.
func New(pool *pgxpool.Pool, base map[string]string) *Service {
	s := &Service{pool: pool, base: map[string]string{}, deployment: map[string]bool{}, saved: map[string]Saved{}}
	for k, v := range base {
		s.base[k] = v
		s.deployment[k] = strings.TrimSpace(os.Getenv(k)) != ""
	}
	return s
}

// OnChange runs fn after the saved values change, and on the first Refresh.
func (s *Service) OnChange(fn func()) {
	s.mu.Lock()
	s.hooks = append(s.hooks, fn)
	s.mu.Unlock()
}

// SetPayrollBlockers installs the payroll prerequisites check.
func (s *Service) SetPayrollBlockers(fn func(ctx context.Context) ([]string, error)) {
	s.payrollBlockers = fn
}

// Value is the value in force.
func (s *Service) Value(key string) string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v, ok := s.saved[key]; ok {
		return v.Value
	}
	return s.base[key]
}

// Bool is a Bool switch in force.
func (s *Service) Bool(key string) bool { return s.Value(key) == "true" }

// Source is where the value in force comes from: "saved" (with who and when),
// "deployment" (a Railway variable) or "default".
func (s *Service) Source(key string) (string, *Saved) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v, ok := s.saved[key]; ok {
		return "saved", &v
	}
	if s.deployment[key] {
		return "deployment", nil
	}
	return "default", nil
}

// Base is the value with nothing saved.
func (s *Service) Base(key string) string { return s.base[key] }

// Refresh re-reads the saved values and runs the hooks when they changed.
func (s *Service) Refresh(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT key, value, revision, saved_by, saved_by_name, reason, saved_at
		FROM erp_service_settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := map[string]Saved{}
	for rows.Next() {
		var key string
		var v Saved
		if err := rows.Scan(&key, &v.Value, &v.Revision, &v.SavedBy, &v.SavedByName, &v.Reason, &v.SavedAt); err != nil {
			return err
		}
		if _, ok := Find(key); ok {
			next[key] = v
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	changed := !sameSaved(s.saved, next) || !s.loaded
	s.loaded = true
	s.saved = next
	hooks := append([]func(){}, s.hooks...)
	s.mu.Unlock()
	if changed {
		for _, fn := range hooks {
			fn()
		}
	}
	return nil
}

func sameSaved(a, b map[string]Saved) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w.Value != v.Value || w.Revision != v.Revision {
			return false
		}
	}
	return true
}

// Run re-reads the saved values every so often, so a change saved on another
// copy of the service applies here too.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
				log.Printf("erp: re-reading the HR switches: %v", err)
			}
		}
	}
}

// Set saves a value for a switch.
func (s *Service) Set(ctx context.Context, a Actor, key, value, reason, revision string) (Outcome, error) {
	d, ok := Find(key)
	if !ok {
		return Outcome{}, ErrUnknown
	}
	v, err := d.Normalize(value)
	if err != nil {
		return Outcome{}, err
	}
	return s.change(ctx, a, d, &v, reason, revision)
}

// Reset removes the saved value, so the Railway variable (or default) applies.
func (s *Service) Reset(ctx context.Context, a Actor, key, reason, revision string) (Outcome, error) {
	d, ok := Find(key)
	if !ok {
		return Outcome{}, ErrUnknown
	}
	return s.change(ctx, a, d, nil, reason, revision)
}

func (s *Service) needsConfirm(d Def, oldValue, newValue string) bool {
	return d.Critical && d.Kind == Bool && newValue == "true" && oldValue != "true"
}

func (s *Service) checkPayroll(ctx context.Context, d Def) error {
	if d.Key != KeyPayroll || s.payrollBlockers == nil {
		return nil
	}
	missing, err := s.payrollBlockers(ctx)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return refuse("payroll can't be switched on yet: %s", strings.Join(missing, "; "))
	}
	return nil
}

func (s *Service) change(ctx context.Context, a Actor, d Def, value *string, reason, revision string) (Outcome, error) {
	if !a.HR {
		return Outcome{}, ErrForbidden
	}
	reason = strings.TrimSpace(reason)
	if d.Critical && reason == "" {
		return Outcome{}, refuse("say why: this switch changes how HR works for everybody")
	}
	if len(reason) > 500 {
		return Outcome{}, refuse("keep the reason under 500 characters")
	}
	var out Outcome
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('erp_service_settings:' || $1))`, d.Key); err != nil {
			return err
		}
		var cur Saved
		has := true
		err := tx.QueryRow(ctx, `SELECT value, revision FROM erp_service_settings WHERE key = $1`, d.Key).Scan(&cur.Value, &cur.Revision)
		if errors.Is(err, pgx.ErrNoRows) {
			has = false
		} else if err != nil {
			return err
		}
		if revision != "" && revision != revisionText(has, cur.Revision) {
			return ErrRevision
		}
		oldValue := s.base[d.Key]
		if has {
			oldValue = cur.Value
		}
		newValue := s.base[d.Key]
		if value != nil {
			newValue = *value
		}
		if value == nil && !has {
			return refuse("this switch already uses the Railway value")
		}
		if value != nil && has && cur.Value == *value {
			return refuse("this switch is already set to that")
		}
		action := "set"
		if value == nil {
			action = "reset"
		}
		if s.needsConfirm(d, oldValue, newValue) {
			if err := s.checkPayroll(ctx, d); err != nil {
				return err
			}
			if err := replacePending(ctx, tx, d.Key); err != nil {
				return err
			}
			c, err := insertChange(ctx, tx, d.Key, action, oldValue, value, reason, "pending", string(d.Desk), a)
			out = Outcome{Applied: false, Change: c}
			return err
		}
		if err := replacePending(ctx, tx, d.Key); err != nil {
			return err
		}
		if err := apply(ctx, tx, d.Key, value, reason, a.ID, a.Name); err != nil {
			return err
		}
		c, err := insertChange(ctx, tx, d.Key, action, oldValue, value, reason, "applied", "", a)
		out = Outcome{Applied: true, Change: c}
		return err
	})
	if err != nil {
		return Outcome{}, err
	}
	if out.Applied {
		if err := s.Refresh(ctx); err != nil {
			log.Printf("erp: applying the saved HR switch %s: %v", d.Key, err)
		}
	}
	return out, nil
}

func revisionText(has bool, rev int64) string {
	if !has {
		return "0"
	}
	return strconv.FormatInt(rev, 10)
}

// Revision is the revision a change must name to replace the value in force.
func (s *Service) Revision(key string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.saved[key]
	return revisionText(ok, v.Revision)
}

func replacePending(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, `UPDATE erp_service_setting_changes SET status = 'replaced',
		decision_note = 'Replaced by a newer change', decided_at = NOW()
		WHERE key = $1 AND status = 'pending'`, key)
	return err
}

func apply(ctx context.Context, tx pgx.Tx, key string, value *string, reason, by, byName string) error {
	if value == nil {
		_, err := tx.Exec(ctx, `DELETE FROM erp_service_settings WHERE key = $1`, key)
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO erp_service_settings (key, value, revision, saved_by, saved_by_name, reason, saved_at)
		VALUES ($1, $2, 1, $3, $4, $5, NOW())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, revision = erp_service_settings.revision + 1,
		  saved_by = EXCLUDED.saved_by, saved_by_name = EXCLUDED.saved_by_name, reason = EXCLUDED.reason, saved_at = NOW()`,
		key, *value, by, byName, reason)
	return err
}

const changeColumns = `id, change_no, key, action, old_value, new_value, reason, status, confirm_desk,
	proposed_by, proposed_by_name, decided_by_name, decision_note, decided_at, created_at`

func scanChange(row pgx.Row, viewer string) (Change, error) {
	var c Change
	err := row.Scan(&c.ID, &c.ChangeNo, &c.Key, &c.Action, &c.OldValue, &c.NewValue, &c.Reason, &c.Status, &c.ConfirmDesk,
		&c.ProposedBy, &c.ProposedByName, &c.DecidedByName, &c.DecisionNote, &c.DecidedAt, &c.CreatedAt)
	c.ProposedByMe = viewer != "" && c.ProposedBy == viewer
	return c, err
}

func insertChange(ctx context.Context, tx pgx.Tx, key, action, oldValue string, value *string, reason, status, desk string, a Actor) (Change, error) {
	return scanChange(tx.QueryRow(ctx, `INSERT INTO erp_service_setting_changes
		(change_no, key, action, old_value, new_value, reason, status, confirm_desk, proposed_by, proposed_by_name)
		VALUES ('SW-' || lpad(nextval('erp_service_setting_change_no')::text, 4, '0'), $1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING `+changeColumns, key, action, oldValue, value, reason, status, desk, a.ID, a.Name), a.ID)
}

// Decide is the confirming desk approving or rejecting a change that waits.
func (s *Service) Decide(ctx context.Context, a Actor, id uuid.UUID, approve bool, note string) (Change, error) {
	note = strings.TrimSpace(note)
	if !approve && note == "" {
		return Change{}, refuse("say why, so HR knows what to change")
	}
	var out Change
	applied := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		c, err := scanChange(tx.QueryRow(ctx, `SELECT `+changeColumns+` FROM erp_service_setting_changes
			WHERE id = $1 FOR UPDATE`, id), a.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if (c.ConfirmDesk == string(Finance) && !a.Finance) || (c.ConfirmDesk == string(Director) && !a.Director) || c.ConfirmDesk == "" {
			return ErrForbidden
		}
		if c.Status != "pending" {
			return refuse("this change has already been decided")
		}
		if a.ID == "" || c.ProposedBy == a.ID {
			return refuse("somebody other than who proposed it has to confirm it")
		}
		to := "rejected"
		if approve {
			d, _ := Find(c.Key)
			if err := s.checkPayroll(ctx, d); err != nil {
				return err
			}
			if err := apply(ctx, tx, c.Key, c.NewValue, c.Reason, c.ProposedBy, c.ProposedByName); err != nil {
				return err
			}
			to, applied = "approved", true
		}
		out, err = scanChange(tx.QueryRow(ctx, `UPDATE erp_service_setting_changes SET status = $2, decided_by = $3,
			decided_by_name = $4, decision_note = $5, decided_at = NOW() WHERE id = $1 RETURNING `+changeColumns,
			id, to, a.ID, a.Name, note), a.ID)
		return err
	})
	if err != nil {
		return Change{}, err
	}
	if applied {
		if err := s.Refresh(ctx); err != nil {
			log.Printf("erp: applying the confirmed HR switch %s: %v", out.Key, err)
		}
	}
	return out, nil
}

// Withdraw takes back a change that waits: its proposer, or HR.
func (s *Service) Withdraw(ctx context.Context, a Actor, id uuid.UUID) (Change, error) {
	c, err := scanChange(s.pool.QueryRow(ctx, `UPDATE erp_service_setting_changes SET status = 'withdrawn',
		decided_by = $2, decided_by_name = $3, decision_note = 'Withdrawn', decided_at = NOW()
		WHERE id = $1 AND status = 'pending' AND (proposed_by = $2 OR $4)
		RETURNING `+changeColumns, id, a.ID, a.Name, a.HR), a.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Change{}, refuse("this change is not waiting any more")
	}
	return c, err
}

// Pending is every change that waits.
func (s *Service) Pending(ctx context.Context, viewer string) ([]Change, error) {
	return s.list(ctx, viewer, `WHERE status = 'pending' ORDER BY created_at`)
}

// History is the changes to one switch, newest first.
func (s *Service) History(ctx context.Context, viewer, key string, limit int) ([]Change, error) {
	if _, ok := Find(key); !ok {
		return nil, ErrUnknown
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	return s.list(ctx, viewer, `WHERE key = $1 ORDER BY created_at DESC LIMIT `+strconv.Itoa(limit), key)
}

func (s *Service) list(ctx context.Context, viewer, where string, args ...any) ([]Change, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+changeColumns+` FROM erp_service_setting_changes `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		c, err := scanChange(rows, viewer)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
