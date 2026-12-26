package handlers

import (
	"net/http"
	"strings"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/config"
)

// Gin builds its routing tree at registration and panics on a conflict between
// a static segment and a wildcard. Several routes added for compensation and
// payroll sit under /employees/:employee_no and /payroll/..., so constructing
// the router is itself the assertion.
func newTestRouter(t *testing.T, payrollEnabled bool) *gin.Engine {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("router construction panicked: %v", r)
		}
	}()
	return NewRouter(RouterDeps{
		API:            &API{Cfg: &config.Config{ServiceName: "erp-test"}},
		CORSOrigins:    []string{"http://localhost:3000"},
		PayrollEnabled: payrollEnabled,
	})
}

// hasRoute reports whether a method/path pair is registered. Asserting on the
// route table rather than on a response keeps the test about routing: serving
// the request would exercise handlers that need a database.
func hasRoute(r *gin.Engine, method, path string) bool {
	for _, route := range r.Routes() {
		if route.Method == method && route.Path == path {
			return true
		}
	}
	return false
}

func TestRouterBuilds(t *testing.T) {
	for _, payroll := range []bool{false, true} {
		if r := newTestRouter(t, payroll); r == nil {
			t.Fatal("nil router")
		}
	}
}

// Payroll is behind a switch HR can change while the service runs, so its
// routes are always registered. While payroll is off every one of them answers
// 404 payroll_off before any permission is checked; while it is on they reach
// their permission check (here 401/403: the test router signs nobody in).
func TestPayrollRoutesAreGatedByFlag(t *testing.T) {
	payrollRoutes := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/payroll/runs"},
		{http.MethodGet, "/api/v1/payroll/runs/:id"},
		{http.MethodGet, "/api/v1/payroll/runs/:id/payslips"},
		{http.MethodPost, "/api/v1/payroll/runs"},
		{http.MethodPost, "/api/v1/payroll/runs/:id/approve"},
		{http.MethodPost, "/api/v1/payroll/runs/:id/post"},
		{http.MethodGet, "/api/v1/payroll/tax-table"},
		// Externally-computed payroll is gated by the same flag. The flag also
		// gates listing, approving and posting, so registering this outside the
		// group would let a run be created that could never be read or paid.
		{http.MethodPost, "/api/v1/payroll/external-runs"},
		// So is the approval chain. Its terminal hops call approve and post, so
		// a chain reachable while those are not would be a route that always
		// fails at its last step.
		{http.MethodPost, "/api/v1/payroll/runs/:id/chain"},
		{http.MethodGet, "/api/v1/payroll/runs/:id/approvals"},
	}


	off := newTestRouter(t, false)
	on := newTestRouter(t, true)
	for _, r := range payrollRoutes {
		if !hasRoute(off, r.method, r.path) || !hasRoute(on, r.method, r.path) {
			t.Fatalf("%s %s is not registered", r.method, r.path)
		}
		path := strings.ReplaceAll(r.path, ":id", "00000000-0000-0000-0000-000000000001")
		rec := httptest.NewRecorder()
		off.ServeHTTP(rec, httptest.NewRequest(r.method, path, nil))
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "payroll_off") {
			t.Fatalf("%s %s with payroll off = %d %s, want 404 payroll_off", r.method, path, rec.Code, rec.Body)
		}
		rec = httptest.NewRecorder()
		on.ServeHTTP(rec, httptest.NewRequest(r.method, path, nil))
		if strings.Contains(rec.Body.String(), "payroll_off") {
			t.Fatalf("%s %s with payroll on still answers payroll_off", r.method, path)
		}
	}
}

// Compensation was built and never routed; these are the routes that fixed it.
// They are not behind the payroll flag — a pay rate is needed to value leave
// whether or not payroll is being run.
func TestCompensationRoutesAlwaysRegistered(t *testing.T) {
	r := newTestRouter(t, false)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/employees/:employee_no/compensation"},
		{http.MethodGet, "/api/v1/employees/:employee_no/compensation/history"},
		{http.MethodPut, "/api/v1/employees/:employee_no/compensation"},
	} {
		if !hasRoute(r, route.method, route.path) {
			t.Fatalf("%s %s is not registered", route.method, route.path)
		}
	}
}

func TestHealthIsUnauthenticated(t *testing.T) {
	r := newTestRouter(t, false)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health returned %d, want 200", rec.Code)
	}
}
