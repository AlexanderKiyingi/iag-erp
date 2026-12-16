package main

import (
	"context"
	"log"

	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"

	"iag-erp/backend/internal/config"
	"iag-erp/backend/internal/employeesync"
	"iag-erp/backend/internal/store"
)

// startEmployeeGroupSync keeps auth's employee group in step with HR's roster
// when EMPLOYEE_GROUP_SYNC=true: a push at boot, one shortly after each
// employee create/update, and a full push every EMPLOYEE_GROUP_SYNC_INTERVAL.
func startEmployeeGroupSync(ctx context.Context, cfg *config.Config, st *store.Store) {
	if !cfg.EmployeeGroupSync {
		return
	}
	if cfg.ServiceClientSecret == "" {
		log.Printf("erp: EMPLOYEE_GROUP_SYNC is on but SERVICE_CLIENT_SECRET is unset — employee group not synced")
		return
	}
	syncer := employeesync.New(st, newAuthServiceClient(cfg), cfg.JWTIssuer)
	st.SetRosterChangedHook(syncer.Nudge)
	go syncer.Run(ctx, cfg.EmployeeGroupSyncInterval)
	log.Printf("erp: employee group sync on (every %s and after each employee change)", cfg.EmployeeGroupSyncInterval)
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
