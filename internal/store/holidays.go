package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Holidays: the one calendar behind leave days, the roster, My desk and the
// holiday greetings (migration 032).

// HolidayInput is what HR enters for a holiday.
type HolidayInput struct {
	Name      string `json:"name"`
	Date      string `json:"date"`
	Kind      string `json:"kind"`
	Site      string `json:"site"`
	Status    string `json:"status"`
	Notes     string `json:"notes"`
	Greet     *bool  `json:"greet"`
	Greeting  string `json:"greeting"`
	ToConfirm *bool  `json:"to_confirm"`
}

const holidaySelect = `
	SELECT h.id, h.name, to_char(h.on_date, 'YYYY-MM-DD') AS date, h.kind, h.site,
	       h.status, h.notes, h.greet, h.greeting, h.to_confirm, h.created_at, h.updated_at
	FROM erp_holidays h`

// ListHolidays is the calendar, oldest first, a page at a time; year 0 is
// every year.
func (s *Store) ListHolidays(ctx context.Context, year, limit, offset int) (json.RawMessage, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}
	return jsonRows(ctx, s.pool, holidaySelect+`
		WHERE ($1 = 0 OR EXTRACT(YEAR FROM h.on_date) = $1)
		ORDER BY h.on_date, h.name, h.id
		LIMIT $2 OFFSET $3`, year, limit, offset)
}

func normaliseHolidayKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "public":
		return "Public", nil
	case "company":
		return "Company", nil
	case "religious":
		return "Religious", nil
	}
	return "", refuse("A holiday is Public, Company or Religious")
}

func normaliseHolidayStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "active":
		return "active", nil
	case "inactive":
		return "inactive", nil
	}
	return "", refuse("A holiday is Active or Inactive")
}

// SaveHoliday adds a holiday (id nil) or changes one. A change sends only
// what it changes; a new holiday needs a name and a date.
func (s *Store) SaveHoliday(ctx context.Context, id *uuid.UUID, in HolidayInput) (json.RawMessage, error) {
	name := strings.TrimSpace(in.Name)
	if id == nil && name == "" {
		return nil, refuse("Give the holiday a name")
	}
	if len([]rune(name)) > 80 {
		return nil, refuse("A holiday name is at most 80 characters")
	}
	var day *time.Time
	if strings.TrimSpace(in.Date) != "" {
		d, err := parseDay(in.Date)
		if err != nil {
			return nil, refuse("Give the holiday's date")
		}
		day = &d
	} else if id == nil {
		return nil, refuse("Give the holiday's date")
	}
	var kind, status *string
	if strings.TrimSpace(in.Kind) != "" || id == nil {
		k, err := normaliseHolidayKind(in.Kind)
		if err != nil {
			return nil, err
		}
		kind = &k
	}
	if strings.TrimSpace(in.Status) != "" || id == nil {
		st, err := normaliseHolidayStatus(in.Status)
		if err != nil {
			return nil, err
		}
		status = &st
	}
	greeting := strings.TrimSpace(in.Greeting)
	if err := checkMessage("The greeting", greeting, holidayPlaceholders, false); err != nil {
		return nil, err
	}
	var saved uuid.UUID
	var err error
	if id == nil {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO erp_holidays (name, on_date, kind, site, status, notes, greet, greeting, to_confirm)
			VALUES ($1, $2, $3, $4, $5, $6, COALESCE($7, FALSE), $8, COALESCE($9, FALSE))
			RETURNING id`,
			name, day, kind, strings.TrimSpace(in.Site), status, strings.TrimSpace(in.Notes), in.Greet, greeting, in.ToConfirm).Scan(&saved)
	} else {
		// Empty text fields other than the name clear; nil booleans keep.
		err = s.pool.QueryRow(ctx, `
			UPDATE erp_holidays SET
				name = COALESCE(NULLIF($2, ''), name),
				on_date = COALESCE($3, on_date),
				kind = COALESCE($4, kind),
				site = $5,
				status = COALESCE($6, status),
				notes = $7,
				greet = COALESCE($8, greet),
				greeting = $9,
				to_confirm = COALESCE($10, to_confirm),
				updated_at = NOW()
			WHERE id = $1 RETURNING id`,
			*id, name, day, kind, strings.TrimSpace(in.Site), status, strings.TrimSpace(in.Notes), in.Greet, greeting, in.ToConfirm).Scan(&saved)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return nil, refuse("%s is already on the calendar for that date", firstNonEmpty(name, "That holiday"))
	}
	if err != nil {
		return nil, err
	}
	return jsonRow(ctx, s.pool, holidaySelect+` WHERE h.id = $1`, saved)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// DeactivateHoliday takes a holiday off the calendar. The row stays, so the
// record of it having been published does too.
func (s *Store) DeactivateHoliday(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE erp_holidays SET status = 'inactive', updated_at = NOW() WHERE id = $1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// CopyHolidaysResult says what copying a year did.
type CopyHolidaysResult struct {
	Year      int      `json:"year"`
	Added     int      `json:"added"`
	Skipped   int      `json:"skipped"`
	ToConfirm []string `json:"to_confirm"`
}

var (
	goodFridayName   = regexp.MustCompile(`(?i)good\s+friday`)
	easterMondayName = regexp.MustCompile(`(?i)easter\s+monday`)
	lunarName        = regexp.MustCompile(`(?i)\b(eid|idd)\b`)
)

// nextYearDate is where a holiday falls the year after its date: Good Friday
// and Easter Monday follow Easter; a lunar holiday comes about eleven days
// earlier and needs confirming; every other holiday keeps its day and month.
func nextYearDate(name string, on time.Time, toConfirm bool) (time.Time, bool) {
	year := on.Year() + 1
	switch {
	case goodFridayName.MatchString(name):
		return easterSunday(year).AddDate(0, 0, -2), false
	case easterMondayName.MatchString(name):
		return easterSunday(year).AddDate(0, 0, 1), false
	case toConfirm || lunarName.MatchString(name):
		// The Islamic year is about 354 days, so the date moves back 11 days.
		return on.AddDate(1, 0, -11), true
	}
	if on.Month() == time.February && on.Day() == 29 {
		return time.Date(year, time.February, 28, 0, 0, 0, 0, time.UTC), false
	}
	return time.Date(year, on.Month(), on.Day(), 0, 0, 0, 0, time.UTC), false
}

// easterSunday is Western Easter in the Gregorian calendar (the anonymous
// Gregorian algorithm).
func easterSunday(year int) time.Time {
	a := year % 19
	b := year / 100
	c := year % 100
	d := b / 4
	e := b % 4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i := c / 4
	k := c % 4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := ((h + l - 7*m + 114) % 31) + 1
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}

// CopyHolidaysToYear fills a year from the active holidays of the year
// before. A holiday already in that year by name is left as it is.
func (s *Store) CopyHolidaysToYear(ctx context.Context, year int) (CopyHolidaysResult, error) {
	out := CopyHolidaysResult{Year: year, ToConfirm: []string{}}
	now := time.Now().UTC().Year()
	if year < now || year > now+2 {
		return out, refuse("Holidays can be copied into this year or the next two")
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT name, on_date, kind, site, notes, greet, greeting, to_confirm
			FROM erp_holidays
			WHERE status = 'active' AND EXTRACT(YEAR FROM on_date) = $1
			ORDER BY on_date`, year-1)
		if err != nil {
			return err
		}
		type source struct {
			name, kind, site, notes, greeting string
			on                                time.Time
			greet, toConfirm                  bool
		}
		var sources []source
		for rows.Next() {
			var h source
			if err := rows.Scan(&h.name, &h.on, &h.kind, &h.site, &h.notes, &h.greet, &h.greeting, &h.toConfirm); err != nil {
				rows.Close()
				return err
			}
			sources = append(sources, h)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(sources) == 0 {
			return refuse("There are no active holidays in %d to copy", year-1)
		}
		for _, h := range sources {
			on, confirm := nextYearDate(h.name, h.on, h.toConfirm)
			notes := h.notes
			if confirm && !strings.Contains(strings.ToLower(notes), "confirm") {
				notes = strings.TrimSpace(notes + " Estimated: confirm against the gazette.")
			}
			tag, err := tx.Exec(ctx, `
				INSERT INTO erp_holidays (name, on_date, kind, site, notes, greet, greeting, to_confirm)
				SELECT $1, $2, $3, $4, $5, $6, $7, $8
				WHERE NOT EXISTS (
					SELECT 1 FROM erp_holidays x
					WHERE lower(x.name) = lower($1) AND EXTRACT(YEAR FROM x.on_date) = $9)
				ON CONFLICT DO NOTHING`,
				h.name, on, h.kind, h.site, notes, h.greet, h.greeting, confirm, year)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				out.Skipped++
				continue
			}
			out.Added++
			if confirm {
				out.ToConfirm = append(out.ToConfirm, h.name)
			}
		}
		return nil
	})
	return out, err
}

// EnsureHolidaysAhead fills next year's calendar from this year's once the
// year's last quarter starts, so leave, the roster and "Coming up" never run
// out of holidays at New Year. It does nothing when next year already has
// any holiday, active or not: what HR entered or took off stays as it is. HR
// is told, with the lunar dates to confirm. It answers whether it copied.
func (s *Store) EnsureHolidaysAhead(ctx context.Context, now time.Time) (bool, error) {
	zone, err := time.LoadLocation(CelebrationZone)
	if err != nil {
		return false, err
	}
	local := now.In(zone)
	if local.Month() < time.October {
		return false, nil
	}
	next := local.Year() + 1
	var ahead, source int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE EXTRACT(YEAR FROM on_date) = $1),
		       count(*) FILTER (WHERE EXTRACT(YEAR FROM on_date) = $2 AND status = 'active')
		FROM erp_holidays`, next, next-1).Scan(&ahead, &source); err != nil {
		return false, err
	}
	if ahead > 0 || source == 0 {
		return false, nil
	}
	res, err := s.CopyHolidaysToYear(ctx, next)
	if err != nil || res.Added == 0 {
		return false, err
	}
	title := fmt.Sprintf("%d holidays were added from %d.", next, next-1)
	if len(res.ToConfirm) > 0 {
		title += " Check these dates against the gazette: " + strings.Join(res.ToConfirm, ", ") + "."
	}
	people, err := s.hrDepartmentPeople(ctx)
	if err != nil {
		return true, err
	}
	for _, p := range people {
		if err := notice(ctx, s.pool, &p.id, title, "/leave?view=holidays"); err != nil {
			return true, err
		}
	}
	return true, nil
}
