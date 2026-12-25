package handlers

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// requestEmailLimit is how many request emails one person's sign-in may send
// an hour, counted per message, not per recipient. Raising a request and
// moving it along a chain is a handful; this is room for a busy desk, not for
// a loop.
const (
	requestEmailLimit  = 60
	requestEmailWindow = time.Hour
)

type requestEmailBucket struct {
	count   int
	resetAt time.Time
}

var (
	requestEmailMu      sync.Mutex
	requestEmailBuckets = map[string]*requestEmailBucket{}
)

func allowRequestEmail(who string, now time.Time) bool {
	requestEmailMu.Lock()
	defer requestEmailMu.Unlock()
	// Drop finished windows now and then, so the map does not grow forever.
	if len(requestEmailBuckets) > 1000 {
		for k, b := range requestEmailBuckets {
			if !now.Before(b.resetAt) {
				delete(requestEmailBuckets, k)
			}
		}
	}
	b := requestEmailBuckets[who]
	if b == nil || !now.Before(b.resetAt) {
		requestEmailBuckets[who] = &requestEmailBucket{count: 1, resetAt: now.Add(requestEmailWindow)}
		return true
	}
	if b.count >= requestEmailLimit {
		return false
	}
	b.count++
	return true
}

// SendMyRequestEmails passes a request email from the HR app to the
// notifications service: POST /me/request-emails
// {entity, record_id, event, recipients, subject, text, href}.
// It sits under /me so that anyone who can raise a leave request can tell the
// people who decide it. 202 {queued, refused, failed}; 503 when this service
// has no way to send email.
func (a *API) SendMyRequestEmails(c *gin.Context) {
	if a.Notify == nil || !a.Notify.Enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "code": "email_unavailable",
			"error": "this service is not connected to the notifications service"})
		return
	}
	who := ""
	if claims, ok := appmw.PlatformClaims(c); ok {
		who = strings.TrimSpace(claims.Subject)
	}
	if who == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"ok": false, "error": "sign in to send request emails"})
		return
	}
	var body store.RequestEmailInput
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "send {entity, record_id, event, recipients, subject, text}"})
		return
	}
	if !allowRequestEmail(who, time.Now()) {
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "code": "rate_limited",
			"error": "too many request emails this hour; try again later"})
		return
	}
	result, err := a.Store.SendRequestEmails(c.Request.Context(), a.Notify, a.Cfg.HRAppURL, body)
	if err != nil {
		if errors.Is(err, store.ErrBadInput) {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "the request email is incomplete or malformed: " +
				"entity must be leave-requests or payroll-runs, with a record id, a known event, a subject, a text and 1–50 addresses"})
			return
		}
		writeStoreError(c, err)
		return
	}
	if len(result.Refused) > 0 || result.Failed > 0 {
		log.Printf("request emails %s %s: queued %d, refused %d, failed %d",
			body.Entity, body.Event, result.Queued, len(result.Refused), result.Failed)
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true, "queued": result.Queued, "refused": result.Refused, "failed": result.Failed})
}
