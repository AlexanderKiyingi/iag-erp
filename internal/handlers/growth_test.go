package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-erp/backend/internal/config"
	"iag-erp/backend/internal/ctxkeys"
	"iag-erp/backend/internal/migrate"
	"iag-erp/backend/internal/store"
)

// Who the caller is decides who may sign, so this goes through the handlers.
// Record scoping is off, as it is by default: with it off nobody could
// acknowledge their own review, because an unrestricted scope has no self.
func TestSigningIsDecidedByWhoIsSignedIn(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	api := &API{Cfg: &config.Config{}, Store: st}
	prefix := "S" + strings.ToUpper(uuid.NewString()[:8])
	email := func(who string) string { return strings.ToLower(prefix+who) + "@example.test" }
	for _, who := range []string{"E", "M", "H"} {
		if _, err := st.CreateEmployee(ctx, store.CreateEmployeeInput{EmployeeNo: prefix + who, FirstName: who, LastName: "Test", Email: email(who)}); err != nil {
			t.Fatal(err)
		}
	}
	cycle, err := st.CreateReviewCycle(ctx, store.CreateCycleInput{Code: prefix, PeriodStart: "2026-01-01", PeriodEnd: "2026-06-30"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM erp_review_cycles WHERE id = $1`, cycle.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM erp_employees WHERE employee_no LIKE $1`, prefix+"%")
	}()
	if _, err := st.SetReviewCycleStatus(ctx, cycle.ID, "open"); err != nil {
		t.Fatal(err)
	}
	review, err := st.OpenReview(ctx, prefix, prefix+"E", prefix+"M")
	if err != nil {
		t.Fatal(err)
	}
	rating := 4.0
	for _, in := range []store.AdvanceReviewInput{{To: "manager_review"}, {To: "shared", OverallRating: &rating}} {
		if _, err := st.AdvanceReview(ctx, review.ID, in); err != nil {
			t.Fatal(err)
		}
	}

	gin.SetMode(gin.TestMode)
	post := func(mail, path, body string, perms ...string) int {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("strict_rbac", true)
			c.Set(ctxkeys.UserID, uuid.New())
			c.Set(ctxkeys.Claims, &authclient.Claims{Email: mail, Permissions: perms})
		})
		r.POST("/reviews/:id/advance", api.AdvanceReview)
		r.POST("/reviews/:id/sign", api.SignReview)
		r.POST("/reviews/:id/remind", api.RemindReview)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/reviews/"+review.ID.String()+path, strings.NewReader(body)))
		return w.Code
	}
	for _, step := range []struct {
		what, mail, path, body string
		perms                  []string
		want                   int
	}{
		{"reminders with no email service", email("M"), "/remind", ``, nil, 503},
		{"a stranger", "nobody@example.test", "/sign", `{"party":"manager"}`, nil, 403},
		{"the employee as manager", email("E"), "/sign", `{"party":"manager"}`, nil, 403},
		{"the manager", email("M"), "/sign", `{"party":"manager"}`, nil, 200},
		{"the manager for the employee", email("M"), "/advance", `{"to":"acknowledged"}`, nil, 403},
		{"the employee, the old way", email("E"), "/advance", `{"to":"acknowledged"}`, nil, 200},
		{"HR without HR's permission", email("H"), "/sign", `{"party":"hr"}`, nil, 403},
		{"the manager as HR too", email("M"), "/sign", `{"party":"hr"}`, []string{"erp.manage_performance"}, 409},
		{"HR", email("H"), "/sign", `{"party":"hr"}`, []string{"erp.manage_performance"}, 200},
	} {
		if got := post(step.mail, step.path, step.body, step.perms...); got != step.want {
			t.Errorf("%s: got %d, want %d", step.what, got, step.want)
		}
	}
}
