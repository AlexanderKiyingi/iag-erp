package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/golang-jwt/jwt/v5"

	"iag-erp/backend/internal/config"
	appmw "iag-erp/backend/internal/middleware"
)

// gateHarness serves a JWKS for one throwaway key and builds the real router in
// jwt mode with strict RBAC, so the guards see real verified claims.
type gateHarness struct {
	key    *rsa.PrivateKey
	router http.Handler
}

func newGateHarness(t *testing.T) *gateHarness {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "test", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(jwks.Close)
	v := authclient.NewVerifier(authclient.Options{JWKSURL: jwks.URL, Issuer: "iag-auth", Audience: "iag-erp"})
	if err := v.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := NewRouter(RouterDeps{
		API:          &API{Cfg: &config.Config{ServiceName: "erp-test"}},
		PlatformAuth: appmw.NewPlatformAuth(appmw.PlatformAuthOptions{Mode: "jwt", Verifier: v}),
		StrictRBAC:   true,
	})
	return &gateHarness{key: key, router: r}
}

func (h *gateHarness) token(t *testing.T, principal authclient.PrincipalType, perms ...string) string {
	t.Helper()
	claims := authclient.Claims{
		PrincipalType: principal,
		Permissions:   perms,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "00000000-0000-0000-0000-000000000001",
			Issuer:    "iag-auth",
			Audience:  jwt.ClaimStrings{"iag-erp"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	if principal == authclient.PrincipalService {
		claims.ClientID = "iag-warehouse"
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "test"
	s, err := tok.SignedString(h.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// do serves one request. The API has no store, so a request that gets past its
// guard panics in the handler and gin's recovery answers 500; a guard refusal
// answers 403. That difference is the assertion: these tests are about the
// gate, not the handler.
func (h *gateHarness) do(method, path, token string) int {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(`{"name":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w.Code
}

func TestDepartmentListIsServiceReadable(t *testing.T) {
	t.Setenv("ERP_SERVICE_CALLERS", "") // empty allow-list admits any service caller
	h := newGateHarness(t)
	svc := h.token(t, authclient.PrincipalService)

	for _, path := range []string{"/api/v1/departments", "/api/v1/departments?include_inactive=true"} {
		if code := h.do(http.MethodGet, path, svc); code == http.StatusForbidden || code == http.StatusUnauthorized {
			t.Fatalf("service token refused on GET %s: %d", path, code)
		}
	}
	if code := h.do(http.MethodGet, "/api/v1/departments", h.token(t, authclient.PrincipalUser, "erp.view_employee")); code == http.StatusForbidden {
		t.Fatal("user with erp.view_employee refused")
	}
	if code := h.do(http.MethodGet, "/api/v1/departments", h.token(t, authclient.PrincipalUser, "erp.view_leave")); code != http.StatusForbidden {
		t.Fatalf("user without erp.view_employee got %d, want 403", code)
	}
}

// Opening the list to services must not open anything else on departments.
func TestDepartmentOtherRoutesStayUserOnly(t *testing.T) {
	t.Setenv("ERP_SERVICE_CALLERS", "")
	h := newGateHarness(t)
	svc := h.token(t, authclient.PrincipalService)
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/departments/STORES"},
		{http.MethodPost, "/api/v1/departments"},
		{http.MethodPatch, "/api/v1/departments/STORES"},
	} {
		if code := h.do(r.method, r.path, svc); code != http.StatusForbidden {
			t.Errorf("service token on %s %s got %d, want 403", r.method, r.path, code)
		}
	}
}
