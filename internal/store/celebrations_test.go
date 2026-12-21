package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type celebrationMail struct {
	mu   sync.Mutex
	sent []string
	fail bool
}

func (m *celebrationMail) PublishEmail(_ context.Context, _, recipient, _ string, vars map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("bus down")
	}
	m.sent = append(m.sent, recipient+"|"+vars["Title"]+"|"+vars["Body"])
	return nil
}

func (m *celebrationMail) to(recipient string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, s := range m.sent {
		if strings.HasPrefix(s, recipient+"|") {
			out = append(out, s)
		}
	}
	return out
}

func TestEasterAndNextYearDates(t *testing.T) {
	for year, want := range map[int]string{2024: "2024-03-31", 2026: "2026-04-05", 2027: "2027-03-28", 2028: "2028-04-16"} {
		if got := easterSunday(year).Format(dayLayout); got != want {
			t.Errorf("Easter %d = %s, want %s", year, got, want)
		}
	}
	day := func(s string) time.Time { d, _ := time.Parse(dayLayout, s); return d }
	cases := []struct {
		name, from, want string
		confirm          bool
	}{
		{"Good Friday", "2026-04-03", "2027-03-26", false},
		{"Easter Monday", "2026-04-06", "2027-03-29", false},
		{"Independence Day", "2026-10-09", "2027-10-09", false},
		{"Eid al-Fitr", "2026-03-20", "2027-03-09", true},
		{"Leap Day Party", "2028-02-29", "2029-02-28", false},
	}
	for _, c := range cases {
		got, confirm := nextYearDate(c.name, day(c.from), false)
		if got.Format(dayLayout) != c.want || confirm != c.confirm {
			t.Errorf("%s: %s (confirm %v), want %s (confirm %v)", c.name, got.Format(dayLayout), confirm, c.want, c.confirm)
		}
	}
}

func TestCheckMessage(t *testing.T) {
	if err := checkMessage("The birthday message", "Happy {years}", birthdayPlaceholders, true); !errors.Is(err, ErrConflict) ||
		!strings.Contains(err.Error(), "{years}") {
		t.Fatalf("a placeholder the message cannot fill: %v", err)
	}
	if err := checkMessage("The birthday message", "", birthdayPlaceholders, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("an empty message for a kind that is on: %v", err)
	}
	if err := checkMessage("The holiday message", "Happy {holiday}, {first_name}", holidayPlaceholders, true); err != nil {
		t.Fatalf("a good message: %v", err)
	}
}

func TestHolidayCalendar(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	started := time.Now()
	year := time.Now().UTC().Year()
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM erp_holidays WHERE name LIKE $1 OR (EXTRACT(YEAR FROM on_date) = $2 AND created_at >= $3)`,
			f.prefix+"%", year+1, started)
	})

	if _, err := f.store.SaveHoliday(ctx, nil, HolidayInput{Name: f.prefix + " Day"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a holiday with no date: %v", err)
	}
	if _, err := f.store.SaveHoliday(ctx, nil, HolidayInput{Name: f.prefix + " Day", Date: "2026-08-01", Kind: "Festival"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("an unknown kind: %v", err)
	}
	raw, err := f.store.SaveHoliday(ctx, nil, HolidayInput{Name: f.prefix + " Day", Date: "2026-08-01", Kind: "company"})
	if err != nil {
		t.Fatalf("add a holiday: %v", err)
	}
	if !strings.Contains(string(raw), `"kind":"Company"`) || !strings.Contains(string(raw), `"status":"active"`) {
		t.Fatalf("saved holiday: %s", raw)
	}
	if _, err := f.store.SaveHoliday(ctx, nil, HolidayInput{Name: f.prefix + " day", Date: "2026-08-01"}); !errors.Is(err, ErrConflict) ||
		!strings.Contains(err.Error(), "already on the calendar") {
		t.Fatalf("the same holiday twice: %v", err)
	}
	// The calendar the leave count reads is this one.
	days, err := f.store.Holidays(ctx, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || days["2026-08-01"] != f.prefix+" Day" {
		t.Fatalf("the calendar does not hold the new holiday: %v %v", days, err)
	}
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM erp_holidays WHERE name = $1`, f.prefix+" Day").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeactivateHoliday(ctx, mustUUID(t, id)); err != nil {
		t.Fatalf("take the holiday off: %v", err)
	}
	days, _ = f.store.Holidays(ctx, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	if _, still := days["2026-08-01"]; still {
		t.Fatalf("an inactive holiday still counts")
	}

	// Holidays added in the old place would show nowhere.
	if _, err := f.store.CreateSetupItem(ctx, UpsertSetupInput{ItemType: "holiday", Name: "x", Code: f.prefix + "-H"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a holiday setup item: %v", err)
	}

	// Copying next year from this one.
	if _, err := f.store.CopyHolidaysToYear(ctx, year-1); !errors.Is(err, ErrConflict) {
		t.Fatalf("copying into a past year: %v", err)
	}
	for name, date := range map[string]string{
		f.prefix + " Good Friday": easterSunday(year).AddDate(0, 0, -2).Format(dayLayout),
		f.prefix + " Founders":    time.Date(year, 7, 4, 0, 0, 0, 0, time.UTC).Format(dayLayout),
		f.prefix + " Eid al-Adha": time.Date(year, 6, 20, 0, 0, 0, 0, time.UTC).Format(dayLayout),
	} {
		greet := true
		if _, err := f.store.SaveHoliday(ctx, nil, HolidayInput{Name: name, Date: date, Greet: &greet}); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	res, err := f.store.CopyHolidaysToYear(ctx, year+1)
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	if res.Added < 3 {
		t.Fatalf("copy added %d", res.Added)
	}
	check := func(name, want string, confirm bool) {
		t.Helper()
		var got string
		var toConfirm, greet bool
		if err := pool.QueryRow(ctx, `SELECT to_char(on_date, 'YYYY-MM-DD'), to_confirm, greet FROM erp_holidays
			WHERE name = $1 AND EXTRACT(YEAR FROM on_date) = $2`, name, year+1).Scan(&got, &toConfirm, &greet); err != nil {
			t.Fatalf("%s not copied: %v", name, err)
		}
		if got != want || toConfirm != confirm || !greet {
			t.Errorf("%s copied to %s (confirm %v, greet %v), want %s (confirm %v, greet true)", name, got, toConfirm, greet, want, confirm)
		}
	}
	check(f.prefix+" Good Friday", easterSunday(year+1).AddDate(0, 0, -2).Format(dayLayout), false)
	check(f.prefix+" Founders", time.Date(year+1, 7, 4, 0, 0, 0, 0, time.UTC).Format(dayLayout), false)
	check(f.prefix+" Eid al-Adha", time.Date(year+1, 6, 9, 0, 0, 0, 0, time.UTC).Format(dayLayout), true)
	again, err := f.store.CopyHolidaysToYear(ctx, year+1)
	if err != nil || again.Added != 0 {
		t.Fatalf("copying twice added %d: %v", again.Added, err)
	}
}

func TestCelebrations(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM erp_celebration_log WHERE recipient LIKE $1 OR about LIKE $1
			OR about IN (SELECT id::text FROM erp_holidays WHERE name LIKE $1)`, f.prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM erp_holidays WHERE name LIKE $1`, f.prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM erp_celebration_settings`)
	})

	mgr := f.newEmployee("MGR", "")
	bday := f.newEmployee("BDAY", "")
	anniv := f.newEmployee("ANNIV", "")
	leap := f.newEmployee("LEAP", "")
	gone := f.newEmployee("GONE", "")
	set := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	set(`UPDATE erp_employees SET email = $2 WHERE employee_no = $1`, mgr.EmployeeNo, strings.ToLower(f.prefix)+"-mgr@example.test")
	set(`UPDATE erp_employees SET email = $2, birth_date = '1990-03-15', hire_date = '2030-06-01',
		manager_id = (SELECT id FROM erp_employees WHERE employee_no = $3) WHERE employee_no = $1`,
		bday.EmployeeNo, strings.ToLower(f.prefix)+"-bday@example.test", mgr.EmployeeNo)
	set(`UPDATE erp_employees SET email = NULL, hire_date = '2028-03-15' WHERE employee_no = $1`, anniv.EmployeeNo)
	set(`UPDATE erp_employees SET email = $2, birth_date = '1992-02-29' WHERE employee_no = $1`, leap.EmployeeNo, strings.ToLower(f.prefix)+"-leap@example.test")
	set(`UPDATE erp_employees SET email = $2, birth_date = '1990-03-15', status = 'terminated' WHERE employee_no = $1`,
		gone.EmployeeNo, strings.ToLower(f.prefix)+"-gone@example.test")
	set(`DELETE FROM erp_celebration_settings`)

	mail := &celebrationMail{}
	// 05:30 UTC is 08:30 in Kampala.
	at := time.Date(2031, 3, 15, 5, 30, 0, 0, time.UTC)
	noticesOf := func(no string) []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT n.title FROM erp_notices n JOIN erp_employees e ON e.id = n.employee_id
			WHERE e.employee_no = $1 ORDER BY n.created_at`, no)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}

	// Off until HR switches it on.
	res, err := f.store.SendCelebrations(ctx, mail, at, true)
	if err != nil || res.Skipped != "off" || len(mail.to(strings.ToLower(f.prefix)+"-bday@example.test")) != 0 {
		t.Fatalf("sent while off: %+v %v", res, err)
	}

	cfg := defaultCelebrationSettings()
	cfg.Enabled = true
	cfg.BirthdayMessage = "Happy {years}"
	if _, err := f.store.SaveCelebrationSettings(ctx, cfg, mgr.EmployeeNo); !errors.Is(err, ErrConflict) {
		t.Fatalf("a birthday message with {years}: %v", err)
	}
	cfg.BirthdayMessage = "Happy birthday, {first_name}!"
	saved, err := f.store.SaveCelebrationSettings(ctx, cfg, mgr.EmployeeNo)
	if err != nil || !saved.Enabled || saved.UpdatedBy != mgr.EmployeeNo {
		t.Fatalf("save settings: %+v %v", saved, err)
	}

	// Not before the hour HR chose (08:00 Kampala).
	if res, err := f.store.SendCelebrations(ctx, mail, at.Add(-2*time.Hour), false); err != nil || res.Skipped != "not yet" {
		t.Fatalf("sent before the hour: %+v %v", res, err)
	}

	if res, err = f.store.SendCelebrations(ctx, mail, at, false); err != nil {
		t.Fatalf("send: %v", err)
	}
	bdayMail := mail.to(strings.ToLower(f.prefix) + "-bday@example.test")
	if len(bdayMail) != 1 || !strings.Contains(bdayMail[0], "Happy birthday, Test!") {
		t.Fatalf("birthday email: %v", bdayMail)
	}
	if got := noticesOf(bday.EmployeeNo); len(got) != 1 || got[0] != "Happy birthday, Test!" {
		t.Fatalf("birthday notice: %v", got)
	}
	if got := noticesOf(mgr.EmployeeNo); len(got) != 1 || got[0] != "Test BDAY's birthday is today" {
		t.Fatalf("manager notice: %v", got)
	}
	if got := mail.to(strings.ToLower(f.prefix) + "-mgr@example.test"); len(got) != 1 {
		t.Fatalf("manager email: %v", got)
	}
	if got := noticesOf(anniv.EmployeeNo); len(got) != 1 || !strings.Contains(got[0], "3 years with us") {
		t.Fatalf("anniversary notice: %v", got)
	}
	if res.NoEmail < 1 {
		t.Fatalf("a person with no email address is not counted: %+v", res)
	}
	if got := noticesOf(gone.EmployeeNo); len(got) != 0 || len(mail.to(strings.ToLower(f.prefix)+"-gone@example.test")) != 0 {
		t.Fatalf("someone who left was greeted: %v", got)
	}
	// Started in 2030: not a year yet on 15 March 2031, and not their day.
	for _, n := range noticesOf(bday.EmployeeNo) {
		if strings.Contains(n, "with us") {
			t.Fatalf("an anniversary under a year: %v", n)
		}
	}

	// Again the same day: nothing twice.
	if _, err := f.store.SendCelebrations(ctx, mail, at.Add(3*time.Hour), false); err != nil {
		t.Fatal(err)
	}
	if len(mail.to(strings.ToLower(f.prefix)+"-bday@example.test")) != 1 || len(noticesOf(bday.EmployeeNo)) != 1 {
		t.Fatalf("sent twice")
	}

	// A holiday greeting the day before.
	greet := true
	if _, err := f.store.SaveHoliday(ctx, nil, HolidayInput{Name: f.prefix + " Day", Date: "2031-03-16", Greet: &greet,
		Greeting: "Enjoy {holiday}, {first_name}"}); err != nil {
		t.Fatal(err)
	}
	cfg.HolidayWhen = "eve"
	if _, err := f.store.SaveCelebrationSettings(ctx, cfg, mgr.EmployeeNo); err != nil {
		t.Fatal(err)
	}
	if res, err = f.store.SendCelebrations(ctx, mail, at.Add(4*time.Hour), false); err != nil || res.Holidays != 1 {
		t.Fatalf("holiday eve: %+v %v", res, err)
	}
	want := "Enjoy " + f.prefix + " Day, Test"
	if got := noticesOf(bday.EmployeeNo); len(got) != 2 || got[1] != want {
		t.Fatalf("holiday notice: %v", got)
	}
	// Switching to the day itself does not greet again.
	cfg.HolidayWhen = "day"
	if _, err := f.store.SaveCelebrationSettings(ctx, cfg, mgr.EmployeeNo); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SendCelebrations(ctx, mail, at.AddDate(0, 0, 1), false); err != nil {
		t.Fatal(err)
	}
	if got := noticesOf(bday.EmployeeNo); len(got) != 2 {
		t.Fatalf("greeted twice for one holiday: %v", got)
	}

	// 29 February birthdays come on the 28th in a year without one; a failed
	// email goes again on the next run.
	leapAddr := strings.ToLower(f.prefix) + "-leap@example.test"
	mail.fail = true
	feb28 := time.Date(2031, 2, 28, 6, 0, 0, 0, time.UTC)
	if res, err = f.store.SendCelebrations(ctx, mail, feb28, false); err != nil || res.Failed < 1 {
		t.Fatalf("failed email: %+v %v", res, err)
	}
	birthdays := func() int {
		n := 0
		for _, s := range noticesOf(leap.EmployeeNo) {
			if s == "Happy birthday, Test!" {
				n++
			}
		}
		return n
	}
	if birthdays() != 1 {
		t.Fatalf("leap-day birthday notice: %v", noticesOf(leap.EmployeeNo))
	}
	mail.fail = false
	if _, err := f.store.SendCelebrations(ctx, mail, feb28.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	var leapBirthday []string
	for _, m := range mail.to(leapAddr) {
		if strings.Contains(m, "|Happy birthday|") {
			leapBirthday = append(leapBirthday, m)
		}
	}
	if got := leapBirthday; len(got) != 1 {
		t.Fatalf("the failed email was not retried once: %v", got)
	}
	if birthdays() != 1 {
		t.Fatalf("notice repeated on retry: %v", noticesOf(leap.EmployeeNo))
	}

	// What was sent, by name.
	raw, err := f.store.CelebrationsSent(ctx, 200)
	if err != nil || !strings.Contains(string(raw), `"about":"Test BDAY"`) || !strings.Contains(string(raw), `"about":"`+f.prefix+` Day"`) {
		t.Fatalf("sent list: %s %v", raw, err)
	}
}

func mustUUID(t *testing.T, raw string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestEnsureHolidaysAhead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	started := time.Now()
	year := time.Now().UTC().Year()
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM erp_holidays WHERE name LIKE $1 OR (EXTRACT(YEAR FROM on_date) = $2 AND created_at >= $3)`,
			f.prefix+"%", year+1, started)
	})
	var already int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM erp_holidays WHERE EXTRACT(YEAR FROM on_date) = $1`, year+1).Scan(&already); err != nil {
		t.Fatal(err)
	}
	if already > 0 {
		t.Skipf("%d already has holidays in this database", year+1)
	}
	if _, err := f.store.SaveHoliday(ctx, nil, HolidayInput{Name: f.prefix + " Heroes", Date: fmt.Sprintf("%d-06-09", year)}); err != nil {
		t.Fatal(err)
	}
	// Before October: nothing yet.
	if done, err := f.store.EnsureHolidaysAhead(ctx, time.Date(year, 9, 30, 12, 0, 0, 0, time.UTC)); err != nil || done {
		t.Fatalf("filled before October: %v %v", done, err)
	}
	if done, err := f.store.EnsureHolidaysAhead(ctx, time.Date(year, 10, 1, 12, 0, 0, 0, time.UTC)); err != nil || !done {
		t.Fatalf("did not fill next year: %v %v", done, err)
	}
	var on string
	if err := pool.QueryRow(ctx, `SELECT to_char(on_date, 'YYYY-MM-DD') FROM erp_holidays WHERE name = $1 AND EXTRACT(YEAR FROM on_date) = $2`,
		f.prefix+" Heroes", year+1).Scan(&on); err != nil || on != fmt.Sprintf("%d-06-09", year+1) {
		t.Fatalf("copied to %q: %v", on, err)
	}
	// Once next year has holidays, never again, even after one is taken off.
	if _, err := pool.Exec(ctx, `UPDATE erp_holidays SET status = 'inactive' WHERE EXTRACT(YEAR FROM on_date) = $1`, year+1); err != nil {
		t.Fatal(err)
	}
	if done, err := f.store.EnsureHolidaysAhead(ctx, time.Date(year, 11, 1, 12, 0, 0, 0, time.UTC)); err != nil || done {
		t.Fatalf("filled twice: %v %v", done, err)
	}
}
