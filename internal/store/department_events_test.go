package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"iag-erp/backend/internal/events"
)

type recordedEvent struct {
	eventType string
	data      map[string]any
	key       string
}

type fakeBus struct{ got []recordedEvent }

func (f *fakeBus) Publish(_ context.Context, eventType string, data map[string]any, key string) {
	f.got = append(f.got, recordedEvent{eventType, data, key})
}

func TestEmitDepartment_payloadAndKey(t *testing.T) {
	bus := &fakeBus{}
	s := &Store{}
	s.SetEventBus(bus)
	plant := "KAMPALA"
	d := &Department{Code: "STORES", Name: "Stores", Active: true, PlantCode: &plant}

	before := time.Now().UTC()
	s.emitDepartment(context.Background(), events.TypeDepartmentCreated, d)

	if len(bus.got) != 1 {
		t.Fatalf("published %d events, want 1", len(bus.got))
	}
	ev := bus.got[0]
	if ev.eventType != "erp.department.created" {
		t.Fatalf("type = %q", ev.eventType)
	}
	if ev.key != "STORES" {
		t.Fatalf("key = %q, want the department code", ev.key)
	}
	if ev.data["code"] != "STORES" || ev.data["name"] != "Stores" || ev.data["active"] != true {
		t.Fatalf("payload = %#v", ev.data)
	}
	if ev.data["plant_code"] != "KAMPALA" {
		t.Fatalf("plant_code = %#v", ev.data["plant_code"])
	}
	ts, ok := ev.data["updated_at"].(string)
	if !ok {
		t.Fatalf("updated_at missing: %#v", ev.data)
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil || at.Before(before.Add(-time.Second)) {
		t.Fatalf("updated_at = %q (%v)", ts, err)
	}
	if _, ok := ev.data["parent_code"]; ok {
		t.Fatal("departments have no parent; parent_code must not be sent")
	}
	if _, ok := ev.data["id"]; ok {
		t.Fatal("the database id must not be in the payload; consumers key by code")
	}
}

func TestEmitDepartment_noPlantOmitsKey(t *testing.T) {
	data := departmentEventData(&Department{Code: "HR", Name: "Human Resources"}, time.Now())
	if _, ok := data["plant_code"]; ok {
		t.Fatalf("plant_code sent for a department with none: %#v", data)
	}
	if data["active"] != false {
		t.Fatalf("active must always be present: %#v", data)
	}
}

func TestEmitDepartment_noBusIsSafe(t *testing.T) {
	(&Store{}).emitDepartment(context.Background(), events.TypeDepartmentUpdated, &Department{Code: "X"})
}

func TestDepartmentUpdateEventType(t *testing.T) {
	cases := []struct {
		was, now bool
		want     string
	}{
		{true, true, "erp.department.updated"},
		{false, false, "erp.department.updated"},
		{true, false, "erp.department.deactivated"},
		{false, true, "erp.department.reactivated"},
	}
	for _, c := range cases {
		if got := departmentUpdateEventType(c.was, c.now); got != c.want {
			t.Errorf("was=%v now=%v: got %q want %q", c.was, c.now, got, c.want)
		}
	}
}

func TestDepartmentCodeIsImmutable(t *testing.T) {
	ok := []struct{ path, body string }{
		{"STORES", ""},
		{"STORES", "STORES"},
		{"stores", " Stores "},
	}
	for _, c := range ok {
		if err := checkDepartmentCodeUnchanged(c.path, c.body); err != nil {
			t.Errorf("path=%q body=%q refused: %v", c.path, c.body, err)
		}
	}
	err := checkDepartmentCodeUnchanged("STORES", "WAREHOUSE")
	if !errors.Is(err, ErrDepartmentCodeImmutable) || !errors.Is(err, ErrBadInput) {
		t.Fatalf("code change not refused as bad input: %v", err)
	}
	// The store refuses before touching the database (the Store has no pool).
	if _, err := (&Store{}).UpdateDepartment(context.Background(), "STORES", UpdateDepartmentInput{Code: "WAREHOUSE", Name: "Warehouse"}); !errors.Is(err, ErrDepartmentCodeImmutable) {
		t.Fatalf("UpdateDepartment: %v", err)
	}
}
