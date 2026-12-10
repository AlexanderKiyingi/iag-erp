package auditlog

import (
	"context"
	"os"
	"testing"
	"time"

	"iag-erp/backend/internal/db"
)

// Rows queued by LogAPIRequest reach erp_api_audit by Close at the latest,
// stamped with the request time rather than the flush time.
//
// Needs a migrated database: TEST_DATABASE_URL=... go test ./internal/auditlog
func TestLogAPIRequestIsBatchedAndFlushedOnClose(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	marker := "/__audit_batch_probe/" + time.Now().Format("150405.000000")
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM erp_api_audit WHERE path = $1`, marker) })

	s := NewStore(pool)
	before := time.Now().Add(-time.Second)
	for i := 0; i < 250; i++ {
		if err := s.LogAPIRequest(ctx, "GET", marker, 200, "probe", i, "10.0.0.1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}

	var n int
	var oldest time.Time
	if err := pool.QueryRow(ctx,
		`SELECT count(*), min(logged_at) FROM erp_api_audit WHERE path = $1`, marker,
	).Scan(&n, &oldest); err != nil {
		t.Fatal(err)
	}
	if n != 250 {
		t.Fatalf("rows after Close = %d, want 250", n)
	}
	if oldest.Before(before) {
		t.Fatalf("logged_at %v predates the requests (%v)", oldest, before)
	}
}

func TestNilStoreIsInert(t *testing.T) {
	var s *Store
	if err := s.LogAPIRequest(context.Background(), "GET", "/", 200, "", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(nil).Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
