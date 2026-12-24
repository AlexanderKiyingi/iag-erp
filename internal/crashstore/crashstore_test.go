package crashstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// Needs a Redis: CRASH_REDIS_TEST_URL=redis://localhost:6379/15 (the test
// clears the crash keys it uses).
func testStore(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("CRASH_REDIS_TEST_URL")
	if url == "" {
		t.Skip("CRASH_REDIS_TEST_URL not set")
	}
	s, err := New(url)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.Ping(ctx); err != nil {
		t.Skipf("redis not answering: %v", err)
	}
	keys, _ := s.c.Keys(ctx, "erp:crash:*").Result()
	if len(keys) > 0 {
		s.c.Del(ctx, keys...)
	}
	return s
}

func report(t *testing.T, id string, at time.Time) Report {
	t.Helper()
	raw := json.RawMessage(fmt.Sprintf(`{"id":%q,"message":"boom %s","occurredAt":%q,"userId":"forged"}`, id, id, at.Format(time.RFC3339Nano)))
	r, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestUnconfiguredStoreRefuses(t *testing.T) {
	s, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(context.Background(), []Report{{ID: "a"}}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Add without Redis = %v, want ErrNotConfigured", err)
	}
	if _, err := s.List(context.Background(), time.Now().Add(-time.Hour), time.Now(), 0); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("List without Redis = %v, want ErrNotConfigured", err)
	}
}

func TestParseRefusesBadReports(t *testing.T) {
	for name, raw := range map[string]string{
		"not object": `[1]`,
		"no id":      `{"message":"x"}`,
		"bad id":     `{"id":"a b","message":"x"}`,
		"no message": `{"id":"a","message":"  "}`,
	} {
		if _, err := Parse(json.RawMessage(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	big := fmt.Sprintf(`{"id":"a","message":"%s"}`, make([]byte, MaxReportBytes))
	if _, err := Parse(json.RawMessage(big)); !errors.Is(err, ErrInvalid) {
		t.Errorf("oversize: err = %v, want ErrInvalid", err)
	}
	// A clock years out lands now, so the report is in today's window.
	r, err := Parse(json.RawMessage(`{"id":"a","message":"x","occurredAt":"2001-01-01T00:00:00Z"}`))
	if err != nil || time.Since(r.OccurredAt) > time.Minute {
		t.Errorf("old clock: at=%v err=%v, want now", r.OccurredAt, err)
	}
}

func TestReportsKeptAndListedNewestFirstInWindow(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Now()
	if err := s.Add(ctx, []Report{
		report(t, "r1", now.Add(-3*time.Hour)),
		report(t, "r2", now.Add(-2*time.Hour)),
		report(t, "r3", now.Add(-1*time.Hour)),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.List(ctx, now.Add(-150*time.Minute), now, 0)
	if err != nil {
		t.Fatal(err)
	}
	ids := idsOf(t, got)
	if fmt.Sprint(ids) != "[r3 r2]" {
		t.Fatalf("window ids = %v, want [r3 r2]", ids)
	}
	got, _ = s.List(ctx, now.Add(-24*time.Hour), now, 1)
	if ids := idsOf(t, got); fmt.Sprint(ids) != "[r3]" {
		t.Fatalf("limit 1 = %v, want the newest [r3]", ids)
	}
	ttl, _ := s.c.TTL(ctx, eventPrefix+"r1").Result()
	if ttl <= 13*24*time.Hour || ttl > Retention {
		t.Fatalf("ttl = %v, want about %v", ttl, Retention)
	}
	// A report whose body expired is skipped, not returned empty.
	s.c.Del(ctx, eventPrefix+"r3")
	got, _ = s.List(ctx, now.Add(-24*time.Hour), now, 0)
	if ids := idsOf(t, got); fmt.Sprint(ids) != "[r2 r1]" {
		t.Fatalf("after expiry = %v, want [r2 r1]", ids)
	}
}

func idsOf(t *testing.T, raws []json.RawMessage) []string {
	t.Helper()
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m["id"].(string))
	}
	return out
}
