package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// KPIs: a target for one person, and a reading for each month.

// KPI statuses. Close is within 5% of target.
const (
	KPIMet      = "met"
	KPIClose    = "close"
	KPIOffTrack = "off_track"

	// kpiCap stops one KPI far over target from hiding others under it.
	kpiCap = 120.0
)

type KPIReading struct {
	Period time.Time `json:"period"`
	Value  float64   `json:"value"`
	Note   string    `json:"note"`
}

type EmployeeKPI struct {
	ID           uuid.UUID `json:"id"`
	EmployeeNo   string    `json:"employee_no"`
	EmployeeName string    `json:"employee_name"`
	Name         string    `json:"name"`
	Unit         string    `json:"unit"`
	Direction    string    `json:"direction"`
	Target       float64   `json:"target"`
	Weight       float64   `json:"weight"`
	Active       bool      `json:"active"`
	// Readings are the last twelve, oldest first.
	Readings []KPIReading `json:"readings"`
	// Achievement is the latest reading against target, in percent and capped.
	// Nil, with an empty status, until there is a reading.
	Achievement *float64 `json:"achievement_pct,omitempty"`
	Status      string   `json:"status"`
}

// KPIAchievement is a reading as a percentage of target, capped at 120.
func KPIAchievement(direction string, target, value float64) float64 {
	if direction == "lower" {
		if value == 0 {
			return kpiCap
		}
		return math.Min(kpiCap, target/value*100)
	}
	if target <= 0 {
		return 0
	}
	return math.Min(kpiCap, value/target*100)
}

func kpiStatus(achievement float64) string {
	switch {
	case achievement >= 100:
		return KPIMet
	case achievement >= 95:
		return KPIClose
	}
	return KPIOffTrack
}

// KPIScore is the weighted achievement of the active KPIs that have a reading,
// or nil when none does.
func KPIScore(kpis []EmployeeKPI) *float64 {
	var sum, weight float64
	for _, k := range kpis {
		if !k.Active || k.Achievement == nil {
			continue
		}
		sum += *k.Achievement * k.Weight
		weight += k.Weight
	}
	if weight == 0 {
		return nil
	}
	score := math.Round(sum/weight*10) / 10
	return &score
}

const employeeKPIColumns = `k.id, e.employee_no, TRIM(e.first_name || ' ' || e.last_name), k.name, k.unit,
	k.direction, k.target::float8, k.weight::float8, k.active`

func scanEmployeeKPI(row pgx.Row) (*EmployeeKPI, error) {
	k := EmployeeKPI{Readings: []KPIReading{}}
	err := row.Scan(&k.ID, &k.EmployeeNo, &k.EmployeeName, &k.Name, &k.Unit,
		&k.Direction, &k.Target, &k.Weight, &k.Active)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &k, nil
}

func (s *Store) listKPIs(ctx context.Context, where string, args ...any) ([]EmployeeKPI, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+employeeKPIColumns+`
		FROM erp_employee_kpis k JOIN erp_employees e ON e.id = k.employee_id
		WHERE `+where+` ORDER BY e.employee_no, k.active DESC, k.weight DESC, k.name LIMIT 2000`, args...)
	if err != nil {
		return nil, err
	}
	out := []EmployeeKPI{}
	at := map[uuid.UUID]int{}
	ids := []uuid.UUID{}
	for rows.Next() {
		k, err := scanEmployeeKPI(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		at[k.ID] = len(out)
		ids = append(ids, k.ID)
		out = append(out, *k)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}

	readings, err := s.pool.Query(ctx, `
		SELECT kpi_id, period, value::float8, note FROM (
		    SELECT *, ROW_NUMBER() OVER (PARTITION BY kpi_id ORDER BY period DESC) AS n
		    FROM erp_kpi_readings WHERE kpi_id = ANY($1)) r
		WHERE n <= 12 ORDER BY kpi_id, period`, ids)
	if err != nil {
		return nil, err
	}
	defer readings.Close()
	for readings.Next() {
		var id uuid.UUID
		var r KPIReading
		if err := readings.Scan(&id, &r.Period, &r.Value, &r.Note); err != nil {
			return nil, err
		}
		k := &out[at[id]]
		k.Readings = append(k.Readings, r)
	}
	if err := readings.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		k := &out[i]
		if n := len(k.Readings); n > 0 {
			a := KPIAchievement(k.Direction, k.Target, k.Readings[n-1].Value)
			k.Status = kpiStatus(a)
			a = math.Round(a*10) / 10
			k.Achievement = &a
		}
	}
	return out, nil
}

// ListKPIs lists KPIs, retired ones included. restrictTo is the caller's scope.
func (s *Store) ListKPIs(ctx context.Context, employeeNo string, restrictTo []string) ([]EmployeeKPI, error) {
	return s.listKPIs(ctx, `($1 = '' OR e.employee_no = $1) AND ($2::text[] IS NULL OR e.employee_no = ANY($2))`,
		employeeNo, restrictTo)
}

func (s *Store) GetKPI(ctx context.Context, id uuid.UUID) (*EmployeeKPI, error) {
	items, err := s.listKPIs(ctx, `k.id = $1`, id)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return &items[0], nil
}

// KPIInput is used to create and to change. On a change, a nil field is left
// as it is.
type KPIInput struct {
	EmployeeNo string   `json:"employee_no"`
	Name       *string  `json:"name"`
	Unit       *string  `json:"unit"`
	Direction  *string  `json:"direction"`
	Target     *float64 `json:"target"`
	Weight     *float64 `json:"weight"`
	Active     *bool    `json:"active"`
}

func (in KPIInput) apply(k *EmployeeKPI) error {
	if in.Name != nil {
		k.Name = strings.TrimSpace(*in.Name)
	}
	if in.Unit != nil {
		k.Unit = strings.TrimSpace(*in.Unit)
	}
	if in.Direction != nil {
		k.Direction = *in.Direction
	}
	if in.Target != nil {
		k.Target = *in.Target
	}
	if in.Weight != nil {
		k.Weight = *in.Weight
	}
	if in.Active != nil {
		k.Active = *in.Active
	}
	if k.Name == "" || k.Weight <= 0 || k.Target < 0 ||
		(k.Direction != "higher" && k.Direction != "lower") ||
		(k.Direction == "higher" && k.Target == 0) {
		return ErrBadInput
	}
	return nil
}

func (s *Store) CreateKPI(ctx context.Context, in KPIInput) (*EmployeeKPI, error) {
	k := EmployeeKPI{Direction: "higher", Weight: 1, Active: true}
	if err := in.apply(&k); err != nil {
		return nil, err
	}
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		INSERT INTO erp_employee_kpis (employee_id, name, unit, direction, target, weight, active)
		SELECT id, $2, $3, $4, $5, $6, $7 FROM erp_employees WHERE employee_no = $1
		RETURNING id`, in.EmployeeNo, k.Name, k.Unit, k.Direction, k.Target, k.Weight, k.Active).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBadInput
	}
	if err != nil {
		return nil, err
	}
	return s.GetKPI(ctx, id)
}

func (s *Store) UpdateKPI(ctx context.Context, id uuid.UUID, in KPIInput) (*EmployeeKPI, error) {
	k, err := s.GetKPI(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := in.apply(k); err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE erp_employee_kpis SET name = $2, unit = $3, direction = $4, target = $5,
		       weight = $6, active = $7, updated_at = NOW() WHERE id = $1`,
		id, k.Name, k.Unit, k.Direction, k.Target, k.Weight, k.Active); err != nil {
		return nil, err
	}
	return s.GetKPI(ctx, id)
}

// RecordKPIReading sets one month's figure ("2026-12"). Recording a month
// again corrects it.
func (s *Store) RecordKPIReading(ctx context.Context, id uuid.UUID, period string, value float64, note, actorEmployeeNo string) (*EmployeeKPI, error) {
	month, err := time.Parse("2006-01", strings.TrimSpace(period))
	if err != nil || month.After(time.Now()) || value < 0 {
		return nil, ErrBadInput
	}
	k, err := s.GetKPI(ctx, id)
	if err != nil {
		return nil, err
	}
	if !k.Active {
		return nil, ErrConflict
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO erp_kpi_readings (kpi_id, period, value, note, recorded_by_employee_no)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (kpi_id, period) DO UPDATE SET value = EXCLUDED.value, note = EXCLUDED.note,
		    recorded_by_employee_no = EXCLUDED.recorded_by_employee_no, recorded_at = NOW()`,
		id, month, value, strings.TrimSpace(note), actorEmployeeNo); err != nil {
		return nil, err
	}
	return s.GetKPI(ctx, id)
}
