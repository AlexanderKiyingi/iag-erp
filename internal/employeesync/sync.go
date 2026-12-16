// Package employeesync keeps the authentication service's `employee` group in
// step with HR's roster.
//
// The employee group is how the platform tells staff from the other people who
// sign in (supplier-portal accounts, Contract Manager's contractors). It
// carries procurement.request_purchase, so anyone HR has working can send a
// purchase request to procurement from their own department's app.
//
// Each push sends the WHOLE working roster to
// PUT /v1/service/groups/employee/members; auth adds whoever is listed and
// removes whoever is not. A full push rather than per-change deltas means a
// missed push is repaired by the next one, and nothing has to remember state.
package employeesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"iag-erp/backend/internal/store"
)

// RosterSource yields HR's working roster.
type RosterSource interface {
	EmployeeRosterIdentities(ctx context.Context) (store.RosterIdentities, error)
}

// Authorizer attaches a service token for audience iag.authentication
// (platform-go serviceauth.Client).
type Authorizer interface {
	AuthorizeRequest(ctx context.Context, req *http.Request) error
}

// ErrEmptyRoster: nobody on the roster has a login or an email. Pushing it
// would empty the employee group, so it is never sent.
var ErrEmptyRoster = errors.New("employee roster has no identities; not pushed")

// Result is auth's answer to a push.
type Result struct {
	Added             int `json:"added"`
	Removed           int `json:"removed"`
	Unchanged         int `json:"unchanged"`
	SuperusersIgnored int `json:"superusersIgnored"`
	Skipped           struct {
		Emails  []string `json:"emails"`
		UserIDs []string `json:"userIds"`
	} `json:"skipped"`
	// People and WithoutIdentity describe the roster that was sent.
	People          int `json:"-"`
	WithoutIdentity int `json:"-"`
}

// Syncer pushes the roster to auth.
type Syncer struct {
	Source      RosterSource
	Auth        Authorizer
	AuthBaseURL string
	HTTP        *http.Client

	nudge chan struct{}
}

// New builds a Syncer. authBaseURL is the authentication service's URL (the
// same JWT_ISSUER the permission registration uses).
func New(src RosterSource, auth Authorizer, authBaseURL string) *Syncer {
	return &Syncer{
		Source: src, Auth: auth, AuthBaseURL: authBaseURL,
		HTTP:  &http.Client{Timeout: 30 * time.Second},
		nudge: make(chan struct{}, 1),
	}
}

// Nudge asks Run to push soon. It never blocks; nudges arriving while one is
// pending collapse into it.
func (s *Syncer) Nudge() {
	if s == nil || s.nudge == nil {
		return
	}
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

// Push sends the whole working roster once.
func (s *Syncer) Push(ctx context.Context) (Result, error) {
	var res Result
	roster, err := s.Source.EmployeeRosterIdentities(ctx)
	if err != nil {
		return res, fmt.Errorf("read roster: %w", err)
	}
	if len(roster.UserIDs)+len(roster.Emails) == 0 {
		return res, ErrEmptyRoster
	}
	body, err := json.Marshal(map[string][]string{
		"userIds": nonNil(roster.UserIDs),
		"emails":  nonNil(roster.Emails),
	})
	if err != nil {
		return res, err
	}
	endpoint := strings.TrimRight(s.AuthBaseURL, "/") + "/v1/service/groups/employee/members"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return res, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if err := s.Auth.AuthorizeRequest(ctx, req); err != nil {
		return res, fmt.Errorf("service token: %w", err)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return res, fmt.Errorf("auth answered %d: %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, fmt.Errorf("decode auth answer: %w", err)
	}
	res.People, res.WithoutIdentity = roster.People, roster.WithoutIdentity
	return res, nil
}

// Run pushes at start, on every Nudge (after a short settle so a burst of
// edits is one push), and every interval as a safety net. It returns when ctx
// ends.
func (s *Syncer) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	const settle = 5 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.pushAndLog(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.nudge:
			select {
			case <-ctx.Done():
				return
			case <-time.After(settle):
			}
		}
		s.pushAndLog(ctx)
	}
}

func (s *Syncer) pushAndLog(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := s.Push(pctx)
	if err != nil {
		log.Printf("erp: employee group sync failed: %v", err)
		return
	}
	// Counts only: the skipped list is people's emails.
	log.Printf("erp: employee group synced: added=%d removed=%d unchanged=%d no_login=%d no_identity=%d",
		res.Added, res.Removed, res.Unchanged,
		len(res.Skipped.Emails)+len(res.Skipped.UserIDs), res.WithoutIdentity)
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
