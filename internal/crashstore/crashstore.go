// Package crashstore keeps the HR app's crash reports in Redis.
//
// The HR app runs on Vercel and cannot reach Railway's private network, where
// the platform's Redis lives, so it hands each report to this service. The
// app builds the report (id, fingerprint, title); this store keeps it as it
// came for two weeks and returns the ones in a time window. Grouping and
// counting stay in the app.
package crashstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// Retention is how long a report is kept.
	Retention = 14 * 24 * time.Hour
	// MaxReportBytes caps one report as stored.
	MaxReportBytes = 64 << 10
	// MaxPerRequest caps reports in one hand-over.
	MaxPerRequest = 20
	// MaxListed caps reports returned by one read.
	MaxListed = 500

	indexKey    = "erp:crash:index"
	eventPrefix = "erp:crash:event:"
)

// ErrNotConfigured means REDIS_URL is not set on this service.
var ErrNotConfigured = errors.New("crash reports need REDIS_URL on the HR service")

// ErrInvalid is a report this store will not keep.
var ErrInvalid = errors.New("invalid crash report")

// Store is the crash report store. A nil *Store or one without a client
// answers ErrNotConfigured.
type Store struct {
	c *redis.Client
}

// New connects lazily: a Redis that is down at boot must not stop the HR
// service, so the first write finds out instead. An empty URL gives a store
// that answers ErrNotConfigured.
func New(redisURL string) (*Store, error) {
	redisURL = strings.TrimSpace(redisURL)
	if redisURL == "" {
		return &Store{}, nil
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("REDIS_URL: %w", err)
	}
	opt.DialTimeout = 2 * time.Second
	opt.ReadTimeout = 2 * time.Second
	opt.WriteTimeout = 2 * time.Second
	opt.MaxRetries = 1
	return &Store{c: redis.NewClient(opt)}, nil
}

// NewWithClient is for tests.
func NewWithClient(c *redis.Client) *Store { return &Store{c: c} }

// Configured says whether REDIS_URL was given.
func (s *Store) Configured() bool { return s != nil && s.c != nil }

// Ping checks Redis answers, for the boot log.
func (s *Store) Ping(ctx context.Context) error {
	if !s.Configured() {
		return ErrNotConfigured
	}
	return s.c.Ping(ctx).Err()
}

// Report is one crash report as the app built it, plus who sent it as this
// service saw them.
type Report struct {
	ID         string
	OccurredAt time.Time
	Body       map[string]any
}

// Parse checks one report and reads its id and time. The id is the app's; a
// report without one, without a message, or too big is refused.
func Parse(raw json.RawMessage) (Report, error) {
	if len(raw) == 0 || len(raw) > MaxReportBytes {
		return Report{}, fmt.Errorf("%w: empty or over %d bytes", ErrInvalid, MaxReportBytes)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return Report{}, fmt.Errorf("%w: not a JSON object", ErrInvalid)
	}
	id, _ := body["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 64 || strings.ContainsAny(id, " :*?[]\n\r\t") {
		return Report{}, fmt.Errorf("%w: id missing or malformed", ErrInvalid)
	}
	if msg, _ := body["message"].(string); strings.TrimSpace(msg) == "" {
		return Report{}, fmt.Errorf("%w: message missing", ErrInvalid)
	}
	at := time.Now().UTC()
	if s, _ := body["occurredAt"].(string); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			at = t.UTC()
		}
	}
	// A clock far off cannot hide a report from the window or keep it alive.
	if now := time.Now(); at.After(now.Add(time.Hour)) || at.Before(now.Add(-Retention)) {
		at = now.UTC()
	}
	return Report{ID: id, OccurredAt: at, Body: body}, nil
}

// Add keeps the reports. Each lives for Retention; reports older than that
// leave the index.
func (s *Store) Add(ctx context.Context, reports []Report) error {
	if !s.Configured() {
		return ErrNotConfigured
	}
	if len(reports) == 0 {
		return nil
	}
	pipe := s.c.TxPipeline()
	for _, r := range reports {
		b, err := json.Marshal(r.Body)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		pipe.Set(ctx, eventPrefix+r.ID, b, Retention)
		pipe.ZAdd(ctx, indexKey, redis.Z{Score: float64(r.OccurredAt.UnixMilli()), Member: r.ID})
	}
	cutoff := time.Now().Add(-Retention).UnixMilli()
	pipe.ZRemRangeByScore(ctx, indexKey, "-inf", fmt.Sprintf("(%d", cutoff))
	_, err := pipe.Exec(ctx)
	return err
}

// List is the reports that happened between from and to, at most limit
// (MaxListed when 0 or more), the most recent kept when there are more.
func (s *Store) List(ctx context.Context, from, to time.Time, limit int) ([]json.RawMessage, error) {
	if !s.Configured() {
		return nil, ErrNotConfigured
	}
	if limit <= 0 || limit > MaxListed {
		limit = MaxListed
	}
	ids, err := s.c.ZRevRangeByScore(ctx, indexKey, &redis.ZRangeBy{
		Min:   fmt.Sprintf("%d", from.UnixMilli()),
		Max:   fmt.Sprintf("%d", to.UnixMilli()),
		Count: int64(limit),
	}).Result()
	if err != nil {
		return nil, err
	}
	out := make([]json.RawMessage, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = eventPrefix + id
	}
	vals, err := s.c.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for _, v := range vals {
		str, ok := v.(string)
		if !ok || !json.Valid([]byte(str)) {
			continue // expired between the two reads
		}
		out = append(out, json.RawMessage(str))
	}
	return out, nil
}

// LogStatus says at boot whether crash reports can be kept.
func (s *Store) LogStatus(ctx context.Context) {
	if !s.Configured() {
		log.Printf("erp: REDIS_URL unset — the HR app's crash reports are not kept")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := s.Ping(ctx); err != nil {
		log.Printf("erp: Redis for crash reports does not answer yet: %v", err)
		return
	}
	log.Printf("erp: crash reports kept in Redis")
}
