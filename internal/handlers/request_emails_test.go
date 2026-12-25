package handlers

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/notify"
)

func TestRequestEmailsWithoutNotificationsAnswer503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	api := &API{Notify: notify.New(notify.Config{})}
	r := gin.New()
	r.POST("/me/request-emails", api.SendMyRequestEmails)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/me/request-emails", bytes.NewBufferString(`{}`)))
	if w.Code != http.StatusServiceUnavailable || !bytes.Contains(w.Body.Bytes(), []byte("email_unavailable")) {
		t.Fatalf("POST = %d %s, want 503 email_unavailable", w.Code, w.Body)
	}
}

func TestRequestEmailRateLimit(t *testing.T) {
	now := time.Now()
	who := "rate-limit-test-" + now.Format(time.RFC3339Nano)
	for i := 0; i < requestEmailLimit; i++ {
		if !allowRequestEmail(who, now) {
			t.Fatalf("message %d refused, want %d allowed an hour", i+1, requestEmailLimit)
		}
	}
	if allowRequestEmail(who, now) {
		t.Fatalf("message %d allowed, want it refused", requestEmailLimit+1)
	}
	if !allowRequestEmail("someone-else-"+who, now) {
		t.Fatal("another person was refused: the limit is per person")
	}
	if !allowRequestEmail(who, now.Add(requestEmailWindow)) {
		t.Fatal("still refused after the hour")
	}
}
