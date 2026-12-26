package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // the container may have no zone files

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"iag-erp/backend/internal/notify"
)

// Celebrations: birthday, work-anniversary and holiday messages (migration
// 032). The server runs SendCelebrations every hour; it sends nothing until HR
// switches celebrations on, and nothing before the hour HR chose, in Kampala
// time. Every message is logged once, so a later run the same day sends only
// what has not gone yet.

// CelebrationZone is the clock celebrations keep.
const CelebrationZone = "Africa/Kampala"

// CelebrationSettings is what HR decides.
type CelebrationSettings struct {
	// Enabled is the switch: off, nothing is sent.
	Enabled       bool `json:"enabled"`
	Birthdays     bool `json:"birthdays"`
	Anniversaries bool `json:"anniversaries"`
	Holidays      bool `json:"holidays"`
	// HolidayWhen is "day" (on the holiday) or "eve" (the day before).
	HolidayWhen string `json:"holiday_when"`
	// SendHour is the hour of the day, Kampala time, messages go out from.
	SendHour int `json:"send_hour"`
	// Email sends each message by email as well as in the app.
	Email bool `json:"email"`
	// TellManager tells a person's manager about their birthday or anniversary.
	TellManager bool `json:"tell_manager"`
	// TellHR tells the HR department about every birthday and anniversary.
	TellHR             bool       `json:"tell_hr"`
	BirthdayMessage    string     `json:"birthday_message"`
	AnniversaryMessage string     `json:"anniversary_message"`
	HolidayMessage     string     `json:"holiday_message"`
	UpdatedBy          string     `json:"updated_by,omitempty"`
	UpdatedAt          *time.Time `json:"updated_at,omitempty"`
}

func defaultCelebrationSettings() CelebrationSettings {
	return CelebrationSettings{
		Birthdays: true, Anniversaries: true, Holidays: true,
		HolidayWhen: "day", SendHour: 8, Email: true, TellManager: true,
		BirthdayMessage:    "Happy birthday, {first_name}! Wishing you a wonderful day and a great year ahead.",
		AnniversaryMessage: "Congratulations, {first_name}, on {years} with us! Thank you for all your work.",
		HolidayMessage:     "Wishing you a happy {holiday}, {first_name}!",
	}
}

var (
	placeholderRE           = regexp.MustCompile(`\{[^{}]*\}`)
	birthdayPlaceholders    = []string{"{first_name}", "{name}"}
	anniversaryPlaceholders = []string{"{first_name}", "{name}", "{years}"}
	holidayPlaceholders     = []string{"{first_name}", "{name}", "{holiday}"}
)

// checkMessage refuses a message that is too long or names a placeholder the
// message cannot fill.
func checkMessage(label, text string, allowed []string, required bool) error {
	if required && strings.TrimSpace(text) == "" {
		return refuse("%s is empty: write the message people receive", label)
	}
	if len([]rune(text)) > 400 {
		return refuse("%s is at most 400 characters", label)
	}
	for _, p := range placeholderRE.FindAllString(text, -1) {
		known := false
		for _, a := range allowed {
			if p == a {
				known = true
				break
			}
		}
		if !known {
			return refuse("%s uses %s, which it cannot fill: use %s", label, p, strings.Join(allowed, ", "))
		}
	}
	return nil
}

func (c CelebrationSettings) check() error {
	if c.HolidayWhen != "day" && c.HolidayWhen != "eve" {
		return refuse("Holiday greetings go on the day or the day before")
	}
	if c.SendHour < 0 || c.SendHour > 23 {
		return refuse("The sending time is an hour from 00:00 to 23:00")
	}
	if err := checkMessage("The birthday message", c.BirthdayMessage, birthdayPlaceholders, c.Birthdays); err != nil {
		return err
	}
	if err := checkMessage("The anniversary message", c.AnniversaryMessage, anniversaryPlaceholders, c.Anniversaries); err != nil {
		return err
	}
	return checkMessage("The holiday message", c.HolidayMessage, holidayPlaceholders, c.Holidays)
}

// CelebrationSettings is what is in force: the defaults until HR saves.
func (s *Store) CelebrationSettings(ctx context.Context) (CelebrationSettings, error) {
	out := defaultCelebrationSettings()
	var raw []byte
	var by string
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT data, updated_by_employee_no, updated_at FROM erp_celebration_settings`).Scan(&raw, &by, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	out.UpdatedBy, out.UpdatedAt = by, &at
	return out, nil
}

// SaveCelebrationSettings replaces the settings.
func (s *Store) SaveCelebrationSettings(ctx context.Context, in CelebrationSettings, actor string) (CelebrationSettings, error) {
	in.BirthdayMessage = strings.TrimSpace(in.BirthdayMessage)
	in.AnniversaryMessage = strings.TrimSpace(in.AnniversaryMessage)
	in.HolidayMessage = strings.TrimSpace(in.HolidayMessage)
	if err := in.check(); err != nil {
		return in, err
	}
	if actor == "" {
		return in, ErrForbidden
	}
	in.UpdatedBy, in.UpdatedAt = "", nil
	raw, err := json.Marshal(in)
	if err != nil {
		return in, err
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO erp_celebration_settings (id, data, updated_by_employee_no, updated_at) VALUES (TRUE, $1, $2, NOW())
		ON CONFLICT (id) DO UPDATE SET data = EXCLUDED.data,
			updated_by_employee_no = EXCLUDED.updated_by_employee_no, updated_at = NOW()`, raw, actor); err != nil {
		return in, err
	}
	return s.CelebrationSettings(ctx)
}

// CelebrationResult says what one run did.
type CelebrationResult struct {
	// Skipped says why nothing was looked at: "off" or "not yet".
	Skipped       string `json:"skipped,omitempty"`
	Day           string `json:"day"`
	Birthdays     int    `json:"birthdays"`
	Anniversaries int    `json:"anniversaries"`
	Holidays      int    `json:"holidays"`
	Notices       int    `json:"notices"`
	Emails        int    `json:"emails"`
	NoEmail       int    `json:"no_email"`
	Failed        int    `json:"failed"`
}

type celebrant struct {
	id                      uuid.UUID
	employeeNo, first, last string
	email                   *string
	managerID               *uuid.UUID
	managerNo               *string
	managerEmail            *string
	managerFirst            *string
	years                   int
}

func (c celebrant) name() string { return strings.TrimSpace(c.first + " " + c.last) }

// yearsText is "1 year", "3 years".
func yearsText(n int) string {
	if n == 1 {
		return "1 year"
	}
	return fmt.Sprintf("%d years", n)
}

func fill(text string, vars map[string]string) string {
	for k, v := range vars {
		text = strings.ReplaceAll(text, k, v)
	}
	return text
}

// sameDayOfYear matches a date to today's day and month; someone born on
// 29 February is celebrated on the 28th in a year without one.
const sameDayOfYearSQL = `(
	(EXTRACT(MONTH FROM %[1]s) = $1 AND EXTRACT(DAY FROM %[1]s) = $2)
	OR ($3 AND EXTRACT(MONTH FROM %[1]s) = 2 AND EXTRACT(DAY FROM %[1]s) = 29))`

// celebrationMailer is a mailer, or nil when email is off or unreachable.
func celebrationMailer(mail Mailer) Mailer {
	if mail == nil {
		return nil
	}
	if p, ok := mail.(*notify.Publisher); ok && !p.Enabled() {
		return nil
	}
	return mail
}

// SendCelebrations sends today's messages. now is the time to act at; force
// sends before the chosen hour (HR's "send today's now"), but never while
// celebrations are switched off.
func (s *Store) SendCelebrations(ctx context.Context, mail Mailer, now time.Time, force bool) (CelebrationResult, error) {
	var out CelebrationResult
	cfg, err := s.CelebrationSettings(ctx)
	if err != nil {
		return out, err
	}
	zone, err := time.LoadLocation(CelebrationZone)
	if err != nil {
		return out, err
	}
	local := now.In(zone)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	out.Day = today.Format(dayLayout)
	if !cfg.Enabled {
		out.Skipped = "off"
		return out, nil
	}
	if !force && local.Hour() < cfg.SendHour {
		out.Skipped = "not yet"
		return out, nil
	}
	if cfg.Email {
		mail = celebrationMailer(mail)
	} else {
		mail = nil
	}
	leapless28 := today.Month() == time.February && today.Day() == 28 &&
		time.Date(today.Year(), time.February, 29, 0, 0, 0, 0, time.UTC).Month() != time.February

	var hr []celebrant
	if cfg.TellHR && (cfg.Birthdays || cfg.Anniversaries) {
		if hr, err = s.hrDepartmentPeople(ctx); err != nil {
			return out, err
		}
	}
	if cfg.Birthdays {
		people, err := s.celebrants(ctx, "e.birth_date", int(today.Month()), today.Day(), leapless28, today)
		if err != nil {
			return out, err
		}
		out.Birthdays = len(people)
		for _, p := range people {
			vars := map[string]string{"{first_name}": p.first, "{name}": p.name()}
			s.celebrate(ctx, &out, mail, "birthday", p, today, "Happy birthday", fill(cfg.BirthdayMessage, vars),
				fmt.Sprintf("%s's birthday is today", p.name()), cfg, hr)
		}
	}
	if cfg.Anniversaries {
		people, err := s.celebrants(ctx, "e.hire_date", int(today.Month()), today.Day(), leapless28, today)
		if err != nil {
			return out, err
		}
		for _, p := range people {
			if p.years < 1 {
				continue
			}
			out.Anniversaries++
			vars := map[string]string{"{first_name}": p.first, "{name}": p.name(), "{years}": yearsText(p.years)}
			s.celebrate(ctx, &out, mail, "anniversary", p, today, "Happy work anniversary", fill(cfg.AnniversaryMessage, vars),
				fmt.Sprintf("%s marks %s with us today", p.name(), yearsText(p.years)), cfg, hr)
		}
	}
	if cfg.Holidays {
		if err := s.greetHolidays(ctx, &out, mail, cfg, today); err != nil {
			return out, err
		}
	}
	return out, nil
}

// celebrants are the people still working whose date column falls today;
// years counts from that date.
func (s *Store) celebrants(ctx context.Context, column string, month, day int, leapless28 bool, today time.Time) ([]celebrant, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT e.id, e.employee_no, e.first_name, e.last_name, e.email,
		       m.id, m.employee_no, m.email, m.first_name,
		       ($4::int - EXTRACT(YEAR FROM %[1]s))::int
		FROM erp_employees e
		LEFT JOIN erp_employees m ON m.id = e.manager_id AND m.status <> 'terminated'
		WHERE e.status IN ('active', 'on_leave', 'probation')
		  AND %[1]s IS NOT NULL AND %[1]s <= $5::date
		  AND `+sameDayOfYearSQL+`
		ORDER BY e.last_name, e.first_name`, column), month, day, leapless28, today.Year(), today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []celebrant
	for rows.Next() {
		var c celebrant
		if err := rows.Scan(&c.id, &c.employeeNo, &c.first, &c.last, &c.email,
			&c.managerID, &c.managerNo, &c.managerEmail, &c.managerFirst, &c.years); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// hrDepartmentPeople are the people in the HR department still working.
func (s *Store) hrDepartmentPeople(ctx context.Context) ([]celebrant, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.id, e.employee_no, e.first_name, e.last_name, e.email
		FROM erp_employees e JOIN erp_departments d ON d.id = e.department_id
		WHERE d.code = $1 AND e.status IN ('active', 'on_leave', 'probation')`, s.hrDepartmentCode())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []celebrant
	for rows.Next() {
		var c celebrant
		if err := rows.Scan(&c.id, &c.employeeNo, &c.first, &c.last, &c.email); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) hrDepartmentCode() string {
	if code := strings.ToUpper(strings.TrimSpace(loadText(&s.hrDepartment))); code != "" {
		return code
	}
	return "HR"
}

// celebrate sends one birthday or anniversary: the greeting to the person,
// and a note to their manager and HR as the settings say.
func (s *Store) celebrate(ctx context.Context, out *CelebrationResult, mail Mailer, kind string, p celebrant, today time.Time,
	title, greeting, note string, cfg CelebrationSettings, hr []celebrant) {
	profile := "/people?view=employees&id=" + url.QueryEscape(p.employeeNo)
	s.deliver(ctx, out, mail, kind, p.employeeNo, today, "person", p.employeeNo, p.id, p.email, p.first, title, greeting, "/me")
	told := map[string]bool{p.employeeNo: true}
	if cfg.TellManager && p.managerID != nil && p.managerNo != nil {
		told[*p.managerNo] = true
		first := ""
		if p.managerFirst != nil {
			first = *p.managerFirst
		}
		s.deliver(ctx, out, mail, kind, p.employeeNo, today, "manager", *p.managerNo, *p.managerID, p.managerEmail, first, title, note, profile)
	}
	for _, h := range hr {
		if told[h.employeeNo] {
			continue
		}
		told[h.employeeNo] = true
		// HR is told in the app only: one email per birthday to the whole
		// department would bury what matters.
		s.deliver(ctx, out, nil, kind, p.employeeNo, today, "hr", h.employeeNo, h.id, nil, h.first, title, note, profile)
	}
}

// greetHolidays greets everyone still working for each holiday marked for a
// greeting that falls today, or tomorrow when greetings go the day before.
func (s *Store) greetHolidays(ctx context.Context, out *CelebrationResult, mail Mailer, cfg CelebrationSettings, today time.Time) error {
	on := today
	if cfg.HolidayWhen == "eve" {
		on = today.AddDate(0, 0, 1)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, greeting FROM erp_holidays
		WHERE status = 'active' AND greet AND on_date = $1 ORDER BY name`, on)
	if err != nil {
		return err
	}
	type holiday struct {
		id             uuid.UUID
		name, greeting string
	}
	var holidays []holiday
	for rows.Next() {
		var h holiday
		if err := rows.Scan(&h.id, &h.name, &h.greeting); err != nil {
			rows.Close()
			return err
		}
		holidays = append(holidays, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(holidays) == 0 {
		return nil
	}
	everyone, err := s.everyoneWorking(ctx)
	if err != nil {
		return err
	}
	for _, h := range holidays {
		out.Holidays++
		message := h.greeting
		if strings.TrimSpace(message) == "" {
			message = cfg.HolidayMessage
		}
		for _, p := range everyone {
			text := fill(message, map[string]string{"{first_name}": p.first, "{name}": p.name(), "{holiday}": h.name})
			// Logged against the holiday's date, so moving between the day and
			// the eve never sends twice.
			s.deliver(ctx, out, mail, "holiday", h.id.String(), on, "everyone", p.employeeNo, p.id, p.email, p.first, h.name, text, "/me")
		}
	}
	return nil
}

func (s *Store) everyoneWorking(ctx context.Context) ([]celebrant, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, employee_no, first_name, last_name, email FROM erp_employees
		WHERE status IN ('active', 'on_leave', 'probation') ORDER BY last_name, first_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []celebrant
	for rows.Next() {
		var c celebrant
		if err := rows.Scan(&c.id, &c.employeeNo, &c.first, &c.last, &c.email); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// deliver sends one message to one person: a notice in the app, and an email
// when a mailer is given and the person has an address. Each channel is logged
// once; a failed email is taken off the log so the next run tries again.
func (s *Store) deliver(ctx context.Context, out *CelebrationResult, mail Mailer, kind, about string, on time.Time,
	role, recipientNo string, recipientID uuid.UUID, email *string, first, title, text, link string) {
	logged := func(channel string) (int64, bool) {
		var id int64
		err := s.pool.QueryRow(ctx, `
			INSERT INTO erp_celebration_log (kind, about, on_date, recipient, role, channel)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING RETURNING id`,
			kind, about, on, recipientNo, role, channel).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false
		}
		if err != nil {
			slog.Warn("celebration log", "kind", kind, "err", err)
			out.Failed++
			return 0, false
		}
		return id, true
	}
	if _, fresh := logged("notice"); fresh {
		noticeText := text
		if len([]rune(noticeText)) > 200 {
			noticeText = string([]rune(noticeText)[:199]) + "…"
		}
		if err := notice(ctx, s.pool, &recipientID, noticeText, link); err != nil {
			slog.Warn("celebration notice", "kind", kind, "err", err)
			out.Failed++
		} else {
			out.Notices++
		}
	}
	if mail == nil {
		return
	}
	if email == nil || strings.TrimSpace(*email) == "" {
		out.NoEmail++
		return
	}
	id, fresh := logged("email")
	if !fresh {
		return
	}
	body := text
	if first != "" && !strings.Contains(text, first) {
		body = fmt.Sprintf("Hello %s,\n\n%s", first, text)
	}
	if err := mail.PublishEmail(ctx, fmt.Sprintf("erp.celebration:%d", id), strings.TrimSpace(*email),
		notify.TemplateAlert, map[string]string{"Title": title, "Body": body}); err != nil {
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = s.pool.Exec(undo, `DELETE FROM erp_celebration_log WHERE id = $1`, id)
		out.Failed++
		return
	}
	out.Emails++
}

// CelebrationsSent is what went out lately, one line per celebration: who or
// what it was for, and how many notices and emails.
func (s *Store) CelebrationsSent(ctx context.Context, limit int) (json.RawMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	return jsonRows(ctx, s.pool, `
		SELECT l.kind, to_char(l.on_date, 'YYYY-MM-DD') AS day,
		       COALESCE(h.name, NULLIF(trim(e.first_name || ' ' || e.last_name), ''), l.about) AS about,
		       count(*) FILTER (WHERE l.channel = 'notice') AS notices,
		       count(*) FILTER (WHERE l.channel = 'email') AS emails,
		       max(l.created_at) AS sent_at
		FROM erp_celebration_log l
		LEFT JOIN erp_employees e ON l.kind <> 'holiday' AND e.employee_no = l.about
		LEFT JOIN erp_holidays h ON l.kind = 'holiday' AND h.id::text = l.about
		GROUP BY l.kind, l.on_date, l.about, h.name, e.first_name, e.last_name
		ORDER BY l.on_date DESC, max(l.created_at) DESC
		LIMIT $1`, limit)
}
