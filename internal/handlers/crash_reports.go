package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/crashstore"
	appmw "iag-erp/backend/internal/middleware"
)

// SaveMyCrashReports keeps crash reports the HR app sends for the person
// signed in. Who they are comes from the sign-in, never from the report.
func (a *API) SaveMyCrashReports(c *gin.Context) {
	var body struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "send {\"events\": [...]}"})
		return
	}
	if n := len(body.Events); n == 0 || n > crashstore.MaxPerRequest {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "send 1–20 crash reports per request"})
		return
	}
	var userID, username, role string
	if claims, ok := appmw.PlatformClaims(c); ok {
		userID = strings.TrimSpace(claims.Subject)
		username = strings.TrimSpace(claims.Email)
		if username == "" {
			username = strings.TrimSpace(claims.Name)
		}
		if claims.IsSuperuser {
			role = "superuser"
		} else if len(claims.Groups) > 0 {
			role = strings.TrimSpace(claims.Groups[0])
		}
	}
	reports := make([]crashstore.Report, 0, len(body.Events))
	for _, raw := range body.Events {
		r, err := crashstore.Parse(raw)
		if err != nil {
			continue
		}
		setOrDrop(r.Body, "userId", userID)
		setOrDrop(r.Body, "username", username)
		setOrDrop(r.Body, "role", role)
		reports = append(reports, r)
	}
	if len(reports) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "no valid crash reports"})
		return
	}
	if err := a.Crash.Add(c.Request.Context(), reports); err != nil {
		writeCrashStoreError(c, err)
		return
	}
	ids := make([]string, len(reports))
	for i, r := range reports {
		ids[i] = r.ID
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true, "accepted": len(reports), "ids": ids, "storage": "redis"})
}

// ListCrashReports is the crash reports between ?from= and ?to= (Unix
// milliseconds; the last 48 hours when absent), newest first, at most ?limit=.
func (a *API) ListCrashReports(c *gin.Context) {
	now := time.Now()
	to := msParam(c.Query("to"), now)
	from := msParam(c.Query("from"), to.Add(-48*time.Hour))
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, err := a.Crash.List(c.Request.Context(), from, to, limit)
	if err != nil {
		writeCrashStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": items, "storage": "redis"})
}

func setOrDrop(m map[string]any, key, val string) {
	if val == "" {
		delete(m, key)
		return
	}
	m[key] = val
}

func msParam(s string, def time.Time) time.Time {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return time.UnixMilli(n)
}

func writeCrashStoreError(c *gin.Context, err error) {
	if errors.Is(err, crashstore.ErrNotConfigured) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "error": err.Error(), "code": "crash_store_unavailable"})
		return
	}
	log.Printf("crash reports: %v", err)
	c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "error": "crash report store did not answer", "code": "crash_store_unavailable"})
}
