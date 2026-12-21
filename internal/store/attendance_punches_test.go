package store

import (
	"context"
	"testing"
	"time"
)

func TestDayClocks(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 21, h, m, 0, 0, time.UTC) }
	p := func(h, m int, dir string) storedPunch { return storedPunch{at: at(h, m), direction: dir} }
	hm := func(tp *time.Time) string {
		if tp == nil {
			return "-"
		}
		return tp.Format("15:04")
	}
	cases := []struct {
		name    string
		punches []storedPunch
		in, out string
	}{
		{"none", nil, "-", "-"},
		{"first in, last out", []storedPunch{p(12, 0, "out"), p(5, 0, "in"), p(13, 0, "in"), p(14, 30, "out")}, "05:00", "14:30"},
		{"no direction: first and last", []storedPunch{p(5, 0, ""), p(9, 0, ""), p(14, 0, "")}, "05:00", "14:00"},
		{"lone punch has no clock-out", []storedPunch{p(5, 0, "")}, "05:00", "-"},
		{"double press is not a day", []storedPunch{p(5, 0, ""), p(5, 1, "")}, "05:00", "-"},
		{"out before the first in is dropped", []storedPunch{p(4, 0, "out"), p(5, 0, "in")}, "05:00", "-"},
		{"only an out", []storedPunch{p(14, 0, "out")}, "-", "14:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, out := dayClocks(tc.punches)
			if hm(in) != tc.in || hm(out) != tc.out {
				t.Fatalf("got in=%s out=%s, want in=%s out=%s", hm(in), hm(out), tc.in, tc.out)
			}
		})
	}
}

// A punch at 01:30 Kampala time is 22:30 UTC the day before. It belongs to the
// local date.
func TestLocalWorkDateUsesKampala(t *testing.T) {
	s := &Store{}
	utc := time.Date(2026, 12, 20, 22, 30, 0, 0, time.UTC)
	if got := s.localWorkDate(utc); got != "2026-12-21" {
		t.Fatalf("localWorkDate = %s, want 2026-12-21", got)
	}
}

func TestRecordDevicePunchesIsIdempotentAndRespectsHRLock(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.store.pool
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM erp_attendance_punches WHERE employee_id IN
			(SELECT id FROM erp_employees WHERE employee_no LIKE $1)`, f.prefix+"%")
	})
	emp := f.newEmployee("DEV", "")
	serial := f.prefix + "-SN1"

	batch := []DevicePunchInput{
		// 06:58 and 17:05 Kampala on 2026-12-21.
		{EmployeeNo: emp.EmployeeNo, DeviceSerial: serial, DeviceEventKey: "1", PunchedAt: "2026-12-21T06:58:00+03:00", Direction: "in", VerifyMode: "fingerprint", DeviceName: "Main gate", Site: "ACP"},
		{EmployeeNo: emp.EmployeeNo, DeviceSerial: serial, DeviceEventKey: "2", PunchedAt: "2026-12-21T17:05:00+03:00", Direction: "out", VerifyMode: "fingerprint", DeviceName: "Main gate", Site: "ACP"},
		{EmployeeNo: f.employeeNo("NOBODY"), DeviceSerial: serial, DeviceEventKey: "3", PunchedAt: "2026-12-21T07:00:00+03:00"},
		{EmployeeNo: emp.EmployeeNo, DeviceSerial: serial, DeviceEventKey: "4", PunchedAt: "not a time"},
	}
	res, err := f.store.RecordDevicePunches(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 2 || res.Duplicates != 0 || len(res.Rejected) != 2 || res.DaysUpdated != 1 {
		t.Fatalf("first batch: %+v", res)
	}

	// Resending is a no-op.
	res, err = f.store.RecordDevicePunches(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 0 || res.Duplicates != 2 || res.DaysUpdated != 0 {
		t.Fatalf("resend: %+v", res)
	}

	day := func() AttendanceRecord {
		items, err := f.store.ListAttendance(ctx, "2026-12-21", "", "", 200, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.EmployeeNo == emp.EmployeeNo {
				return it
			}
		}
		t.Fatal("no attendance row")
		return AttendanceRecord{}
	}
	got := day()
	if got.Source != "device" || got.Method != "biometric" || got.ClockIn == nil || got.ClockOut == nil ||
		got.ClockIn.UTC().Format("15:04") != "03:58" || got.ClockOut.UTC().Format("15:04") != "14:05" {
		t.Fatalf("derived day: %+v", got)
	}

	// HR corrects the clock-out; a later device punch must not change it.
	if _, err := f.store.UpsertAttendance(ctx, CreateAttendanceInput{
		EmployeeNo: emp.EmployeeNo, WorkDate: "2026-12-21",
		ClockOut: "2026-12-21T13:00:00Z", Status: "present",
		Source: "manual", LockedByHR: true,
	}); err != nil {
		t.Fatal(err)
	}
	res, err = f.store.RecordDevicePunches(ctx, []DevicePunchInput{
		{EmployeeNo: emp.EmployeeNo, DeviceSerial: serial, DeviceEventKey: "5", PunchedAt: "2026-12-21T19:00:00+03:00", Direction: "out"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 1 || res.DaysUpdated != 0 {
		t.Fatalf("after lock: %+v", res)
	}
	got = day()
	if !got.LockedByHR || got.ClockOut.UTC().Format("15:04") != "13:00" {
		t.Fatalf("locked day changed: %+v", got)
	}

	punches, err := f.store.ListAttendancePunches(ctx, emp.EmployeeNo, "2026-12-21")
	if err != nil {
		t.Fatal(err)
	}
	if len(punches) != 3 {
		t.Fatalf("want 3 stored punches, got %d", len(punches))
	}
}
