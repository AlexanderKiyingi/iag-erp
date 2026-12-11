package auditlog

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	platformdb "github.com/alvor-technologies/iag-platform-go/db"
)

// Store reads and writes erp_api_audit.
//
// Writes are batched: the middleware records a row for every request, GETs
// included, and an INSERT per request made every read a commit on the primary
// (and put that commit on the request path). LogAPIRequest now queues the row
// and a BatchWriter COPYs the queue once a second, so a read replica can take
// read traffic without the primary still paying a write per read. Up to one
// second of rows is lost if the process dies without Close; the table is
// operational monitoring, not a security ledger. Reads stay on the primary
// pool because the monitoring screens expect to see recent rows.
type Store struct {
	pool   *pgxpool.Pool
	writer *platformdb.BatchWriter
}

var auditColumns = []string{"logged_at", "method", "path", "status_code", "user_name", "duration_ms", "client_ip"}

func NewStore(pool *pgxpool.Pool) *Store {
	s := &Store{pool: pool}
	if pool != nil {
		s.writer = platformdb.NewBatchWriter(pool, platformdb.BatchConfig{
			Table:   pgx.Identifier{"erp_api_audit"},
			Columns: auditColumns,
			OnError: func(err error, rows int) {
				slog.Warn("api audit batch lost", "table", "erp_api_audit", "rows", rows, "err", err)
			},
		})
	}
	return s
}

// LogAPIRequest queues one audit row. It never blocks and never fails the
// request; a full queue drops the row (counted by the writer).
func (s *Store) LogAPIRequest(_ context.Context, method, path string, statusCode int, userName string, durationMs int, clientIP string) error {
	if s == nil {
		return nil
	}
	s.writer.Add(time.Now().UTC(), method, path, int32(statusCode), userName, int32(durationMs), clientIP)
	return nil
}

// Close flushes queued audit rows. Call it after the HTTP server has drained
// and before the pool closes.
func (s *Store) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return s.writer.Close(ctx)
}

func (s *Store) ListAPIAuditLogs(ctx context.Context, limit int) ([]map[string]any, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	// Bounded: erp_api_audit takes a row per API request, so an unqualified
	// COUNT(*) here is a full scan of the fastest-growing table in the
	// service, run to put a number beside at most 200 rows. A total equal
	// to the cap means "at least this many" — see platformdb.IsCapped.
	total, _, err := platformdb.CountBounded(ctx, s.pool, platformdb.DefaultCountCap,
		"FROM erp_api_audit")
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT method, path, status_code, user_name, duration_ms, logged_at
		FROM erp_api_audit ORDER BY logged_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var method, path, user string
		var status, dur int
		var at time.Time
		if err := rows.Scan(&method, &path, &status, &user, &dur, &at); err != nil {
			return nil, 0, err
		}
		out = append(out, map[string]any{
			"method": method, "path": path, "status": status,
			"user": user, "duration_ms": dur, "logged_at": at,
		})
	}
	return out, total, rows.Err()
}

func (s *Store) MonitoringSummary(ctx context.Context) (map[string]any, error) {
	var total24h, errors24h int
	var avgMs float64
	err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE status_code >= 400)::int,
			COALESCE(AVG(duration_ms), 0)
		FROM erp_api_audit
		WHERE logged_at >= NOW() - INTERVAL '24 hours'
	`).Scan(&total24h, &errors24h, &avgMs)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"requests_24h":    total24h,
		"errors_24h":      errors24h,
		"avg_duration_ms": avgMs,
		"database":        true,
	}, nil
}
