package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/crashstore"
)

func crashRouter(t *testing.T, store *crashstore.Store) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	api := &API{Crash: store}
	r := gin.New()
	r.POST("/me/crash-reports", api.SaveMyCrashReports)
	r.GET("/admin/crash-reports", api.ListCrashReports)
	return r
}

func TestCrashReportsWithoutRedisAnswer503(t *testing.T) {
	store, _ := crashstore.New("")
	r := crashRouter(t, store)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/me/crash-reports",
		bytes.NewBufferString(`{"events":[{"id":"a1","message":"boom"}]}`)))
	if w.Code != http.StatusServiceUnavailable || !bytes.Contains(w.Body.Bytes(), []byte("crash_store_unavailable")) {
		t.Fatalf("POST = %d %s, want 503 crash_store_unavailable", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/me/crash-reports", bytes.NewBufferString(`{"events":[]}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty POST = %d, want 400", w.Code)
	}
}

func TestCrashReportsRoundTripDropsForgedIdentity(t *testing.T) {
	url := os.Getenv("CRASH_REDIS_TEST_URL")
	if url == "" {
		t.Skip("CRASH_REDIS_TEST_URL not set")
	}
	store, err := crashstore.New(url)
	if err != nil {
		t.Fatal(err)
	}
	r := crashRouter(t, store)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/me/crash-reports",
		bytes.NewBufferString(`{"events":[{"id":"h1","message":"boom","userId":"someone-else","username":"forged"},{"id":"bad id","message":"x"}]}`)))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s, want 202", w.Code, w.Body)
	}
	var saved struct {
		Accepted int `json:"accepted"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &saved)
	if saved.Accepted != 1 {
		t.Fatalf("accepted = %d, want 1 (the malformed id is skipped)", saved.Accepted)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/crash-reports", nil))
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	var found map[string]any
	for _, e := range list.Data {
		if e["id"] == "h1" {
			found = e
		}
	}
	if found == nil {
		t.Fatalf("h1 not listed: %v", list.Data)
	}
	if _, ok := found["userId"]; ok {
		t.Fatalf("a report sent without a sign-in kept the identity it claimed: %v", found)
	}
}
