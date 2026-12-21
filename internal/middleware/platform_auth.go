package middleware

import (
	"sync"
	"os"
	"fmt"
	"net/http"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-erp/backend/internal/ctxkeys"
)

type PlatformAuth struct {
	authMode string
	verifier *authclient.Verifier
}

type PlatformAuthOptions struct {
	Mode     string
	Verifier *authclient.Verifier
}

func NewPlatformAuth(opts PlatformAuthOptions) *PlatformAuth {
	return &PlatformAuth{
		authMode: opts.Mode,
		verifier: opts.Verifier,
	}
}

func SetAuthMode(c *gin.Context, mode string) {
	c.Set(ctxkeys.AuthMode, mode)
}

func isPublicProbePath(path string) bool {
	switch path {
	case "/health", "/healthz", "/ready":
		return true
	default:
		return false
	}
}

func (m *PlatformAuth) AttachPrincipal() gin.HandlerFunc {
	return func(c *gin.Context) {
		SetAuthMode(c, m.authMode)
		if isPublicProbePath(c.Request.URL.Path) {
			c.Next()
			return
		}
		if m.authMode == "jwt" {
			m.fromJWT(c)
			return
		}
		c.Next()
	}
}

func (m *PlatformAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isPublicProbePath(c.Request.URL.Path) {
			c.Next()
			return
		}
		if _, ok := UserID(c); !ok {
			apierr.Unauthorized(c, "authentication required")
			return
		}
		c.Next()
	}
}

func (m *PlatformAuth) fromJWT(c *gin.Context) {
	if m.verifier == nil {
		apierr.Write(c, http.StatusServiceUnavailable, apierr.CodeServiceUnavailable, "JWT verifier not configured")
		return
	}
	tokenStr := bearerToken(c)
	if tokenStr == "" {
		c.Next()
		return
	}
	claims, err := m.verifier.Verify(tokenStr)
	if err != nil {
		apierr.Unauthorized(c, "invalid or expired token")
		return
	}
	userID, _ := uuid.Parse(claims.Subject)
	setPrincipal(c, userID, claims, claims.Permissions)
	c.Next()
}

func setPrincipal(c *gin.Context, userID uuid.UUID, claims *authclient.Claims, perms []string) {
	c.Set(ctxkeys.UserID, userID)
	c.Set(ctxkeys.Claims, claims)
	c.Set(ctxkeys.Permissions, perms)
}

func UserID(c *gin.Context) (uuid.UUID, bool) {
	v, ok := c.Get(ctxkeys.UserID)
	if !ok {
		return uuid.Nil, false
	}
	id, ok := v.(uuid.UUID)
	return id, ok
}

func PlatformClaims(c *gin.Context) (*authclient.Claims, bool) {
	v, ok := c.Get(ctxkeys.Claims)
	if !ok {
		return nil, false
	}
	cl, ok := v.(*authclient.Claims)
	return cl, ok
}

/*
AllowsPermission answers the same question RequirePermission does, for a handler
that cannot know the codename until it has read the request body.

The approval chain is that case: which permission a hop needs depends on which
desk it moves to — an intermediate review is erp.run_payroll, CEO sign-off is
erp.approve_payroll and the Finance release is erp.post_payroll — and route
middleware runs before anything has parsed the body.

RequirePermission delegates here so a handler-side check and a route-side one
cannot drift apart. Separation of duties enforced by two implementations of the
same rule is separation that lasts until they disagree.
*/
func AllowsPermission(c *gin.Context, code string) bool {
	claims, ok := PlatformClaims(c)
	if !ok {
		// No claims at all: strict RBAC refuses, lenient mode is a local or
		// unwired deployment and lets it through.
		return !isStrictRBAC(c)
	}
	if claims.IsSuperuser || claims.IsStaff || claims.HasPermission(code) {
		return true
	}
	perms, _ := c.Get(ctxkeys.Permissions)
	list, _ := perms.([]string)
	return len(list) == 0 && !isStrictRBAC(c)
}

func RequirePermission(code string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if AllowsPermission(c, code) {
			c.Next()
			return
		}
		apierr.WriteWith(c, http.StatusForbidden, apierr.CodeForbidden,
			"permission denied: "+code, gin.H{"required_permission": code})
	}
}

func RequireAnyPermission(codes ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := PlatformClaims(c)
		if !ok {
			if isStrictRBAC(c) {
				apierr.WriteWith(c, http.StatusForbidden, apierr.CodeForbidden,
					"permission denied", gin.H{"required_permissions": codes})
				return
			}
			c.Next()
			return
		}
		if claims.IsSuperuser || claims.IsStaff {
			c.Next()
			return
		}
		for _, code := range codes {
			if claims.HasPermission(code) {
				c.Next()
				return
			}
		}
		perms, _ := c.Get(ctxkeys.Permissions)
		list, _ := perms.([]string)
		if len(list) == 0 && !isStrictRBAC(c) {
			c.Next()
			return
		}
		apierr.WriteWith(c, http.StatusForbidden, apierr.CodeForbidden,
			"permission denied", gin.H{"required_permissions": codes})
	}
}

func bearerToken(c *gin.Context) string {
	header := c.GetHeader("Authorization")
	if strings.HasPrefix(header, "Bearer ") {
		return strings.TrimPrefix(header, "Bearer ")
	}
	return ""
}

func (m *PlatformAuth) VerifyBearerToken(tokenStr string) (uuid.UUID, *authclient.Claims, error) {
	if m.verifier == nil {
		return uuid.Nil, nil, fmt.Errorf("jwt verifier not configured")
	}
	claims, err := m.verifier.Verify(tokenStr)
	if err != nil {
		return uuid.Nil, nil, err
	}
	userID, _ := uuid.Parse(claims.Subject)
	return userID, claims, nil
}

// RequireServiceOrPermission admits a service-account caller (client
// credentials) on the ERP_SERVICE_CALLERS allow-list, else falls back to the
// permission check. It is for the few read-only routes another service
// keeps a projection from — the operator roster for iag-production — and
// mirrors warehouse's guard on /items. An empty allow-list admits any
// service caller, as there.
func RequireServiceOrPermission(code string) gin.HandlerFunc {
	permGuard := RequirePermission(code)
	return func(c *gin.Context) {
		if claims, ok := PlatformClaims(c); ok && claims != nil && claims.IsService() && serviceCallerAllowed(claims.ClientID) {
			c.Next()
			return
		}
		permGuard(c)
	}
}

// RequireNamedServiceOrPermission admits only the named service client (by
// client id, never "any service"), else falls back to the permission check.
// It is for writes another service makes on HR's behalf, such as device
// punches from iag-access-devices. Service tokens carry no domain permissions
// (only service.invoke), so a plain permission check would refuse them; an
// open allow-list would let every service write.
func RequireNamedServiceOrPermission(clientID, code string) gin.HandlerFunc {
	permGuard := RequirePermission(code)
	clientID = strings.TrimSpace(clientID)
	return func(c *gin.Context) {
		if claims, ok := PlatformClaims(c); ok && claims != nil && claims.IsService() {
			if clientID != "" && claims.ClientID == clientID {
				c.Next()
				return
			}
		}
		permGuard(c)
	}
}

func serviceCallerAllowed(clientID string) bool {
	allow := serviceCallerAllowList()
	if len(allow) == 0 {
		return true
	}
	_, ok := allow[clientID]
	return ok
}

var (
	serviceCallerOnce sync.Once
	serviceCallerSet  map[string]struct{}
)

func serviceCallerAllowList() map[string]struct{} {
	serviceCallerOnce.Do(func() {
		serviceCallerSet = map[string]struct{}{}
		for _, id := range strings.Split(os.Getenv("ERP_SERVICE_CALLERS"), ",") {
			if t := strings.TrimSpace(id); t != "" {
				serviceCallerSet[t] = struct{}{}
			}
		}
	})
	return serviceCallerSet
}
