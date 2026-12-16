package employeesync

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"iag-erp/backend/internal/store"
)

type fakeSource struct{ r store.RosterIdentities }

func (f fakeSource) EmployeeRosterIdentities(context.Context) (store.RosterIdentities, error) {
	return f.r, nil
}

type fakeAuth struct{}

func (fakeAuth) AuthorizeRequest(_ context.Context, req *http.Request) error {
	req.Header.Set("Authorization", "Bearer svc")
	return nil
}

func TestPushSendsWholeRoster(t *testing.T) {
	var got map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/service/groups/employee/members" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer svc" {
			t.Error("no service token")
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"group":"employee","added":2,"removed":1,"unchanged":3,"skipped":{"emails":["new@x.co"],"userIds":[]}}`))
	}))
	defer srv.Close()

	s := New(fakeSource{store.RosterIdentities{
		UserIDs: []string{"8d3f0c43-5b0e-4d58-9d0f-1a2b3c4d5e6f"},
		Emails:  []string{"a@x.co", "new@x.co"},
		People:  3, WithoutIdentity: 1,
	}}, fakeAuth{}, srv.URL+"/")
	res, err := s.Push(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got["emails"], []string{"a@x.co", "new@x.co"}) || len(got["userIds"]) != 1 {
		t.Errorf("payload = %v", got)
	}
	if res.Added != 2 || res.Removed != 1 || res.Unchanged != 3 || !slices.Equal(res.Skipped.Emails, []string{"new@x.co"}) {
		t.Errorf("result = %+v", res)
	}
	if res.People != 3 || res.WithoutIdentity != 1 {
		t.Errorf("roster counts = %+v", res)
	}
}

// An empty roster would strip everyone from the group; it is never sent.
func TestPushRefusesEmptyRoster(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("empty roster was sent")
	}))
	defer srv.Close()
	_, err := New(fakeSource{store.RosterIdentities{People: 4, WithoutIdentity: 4}}, fakeAuth{}, srv.URL).Push(context.Background())
	if !errors.Is(err, ErrEmptyRoster) {
		t.Fatalf("err = %v, want ErrEmptyRoster", err)
	}
}

func TestPushReportsAuthRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"this service may not set the employee roster"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := New(fakeSource{store.RosterIdentities{Emails: []string{"a@x.co"}}}, fakeAuth{}, srv.URL).Push(context.Background())
	if err == nil {
		t.Fatal("want an error for 403")
	}
}

func TestNudgeNeverBlocks(t *testing.T) {
	s := New(fakeSource{}, fakeAuth{}, "http://unused")
	for i := 0; i < 10; i++ {
		s.Nudge()
	}
	var nilSyncer *Syncer
	nilSyncer.Nudge()
}
