package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Service tokens carry only service.invoke, so the device-punch route must
// admit the one named client by id, and refuse every other service.
func TestRequireNamedServiceOrPermission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(claims *authclient.Claims) int {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(strictRBACKey, true)
			if claims != nil {
				setPrincipal(c, uuid.Nil, claims, claims.Permissions)
			}
			c.Next()
		})
		r.POST("/p", RequireNamedServiceOrPermission("iag-access-devices", "erp.record_device_punch"), func(c *gin.Context) {
			c.Status(http.StatusOK)
		})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/p", nil))
		return w.Code
	}
	svc := func(id string) *authclient.Claims {
		return &authclient.Claims{PrincipalType: authclient.PrincipalService, ClientID: id, Permissions: []string{"service.invoke"}}
	}
	cases := []struct {
		name   string
		claims *authclient.Claims
		want   int
	}{
		{"named client", svc("iag-access-devices"), http.StatusOK},
		{"another service", svc("iag-mes"), http.StatusForbidden},
		{"person with the permission", &authclient.Claims{Permissions: []string{"erp.record_device_punch"}}, http.StatusOK},
		{"person without it", &authclient.Claims{Permissions: []string{"erp.change_attendance"}}, http.StatusForbidden},
		{"no token", nil, http.StatusForbidden},
	}
	for _, tc := range cases {
		if got := run(tc.claims); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}
