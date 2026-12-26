package main

import (
	"context"
	"log"
	"sync"
	"time"

	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"

	"iag-erp/backend/internal/config"
	"iag-erp/backend/internal/employeesync"
	"iag-erp/backend/internal/store"
)

// rosterSync keeps auth's employee group in step with HR's roster while
// EMPLOYEE_GROUP_SYNC is on: a push when it starts, one shortly after each
// employee create/update, and a full push every EMPLOYEE_GROUP_SYNC_INTERVAL.
// HR can switch it on or off, or change the interval, while the service runs.
type rosterSync struct {
	ctx context.Context
	cfg *config.Config
	st  *store.Store

	mu       sync.Mutex
	syncer   *employeesync.Syncer
	cancel   context.CancelFunc
	interval time.Duration
}

func newRosterSync(ctx context.Context, cfg *config.Config, st *store.Store) *rosterSync {
	r := &rosterSync{ctx: ctx, cfg: cfg, st: st}
	// One hook for the life of the service; it nudges whichever syncer runs.
	st.SetRosterChangedHook(r.nudge)
	return r
}

func (r *rosterSync) nudge() {
	r.mu.Lock()
	s := r.syncer
	r.mu.Unlock()
	if s != nil {
		s.Nudge()
	}
}

// Apply starts, stops or restarts the sync to match the switches.
func (r *rosterSync) Apply(on bool, interval time.Duration) {
	if interval <= 0 {
		interval = r.cfg.EmployeeGroupSyncInterval
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	running := r.cancel != nil
	if running && on && interval == r.interval {
		return
	}
	if running {
		r.cancel()
		r.cancel, r.syncer = nil, nil
		if !on {
			log.Printf("erp: employee group sync off")
		}
	}
	if !on {
		return
	}
	if r.cfg.ServiceClientSecret == "" {
		log.Printf("erp: EMPLOYEE_GROUP_SYNC is on but SERVICE_CLIENT_SECRET is unset — employee group not synced")
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	r.syncer = employeesync.New(r.st, newAuthServiceClient(r.cfg), r.cfg.JWTIssuer)
	r.cancel, r.interval = cancel, interval
	go r.syncer.Run(ctx, interval)
	log.Printf("erp: employee group sync on (every %s and after each employee change)", interval)
}

// newAuthServiceClient mints client_credentials tokens for the authentication
// service's own endpoints.
func newAuthServiceClient(cfg *config.Config) *platformserviceauth.Client {
	return platformserviceauth.NewClient(platformserviceauth.Options{
		TokenURL:     cfg.AuthTokenURL,
		ClientID:     cfg.ServiceClientID,
		ClientSecret: cfg.ServiceClientSecret,
		Audience:     "iag.authentication",
	})
}
