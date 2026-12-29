package handlers

import (
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

const maxAppChanges = 50

var (
	appSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	uuidRe  = regexp.MustCompile(`(?i)[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)
)

// changeApp is the app the call comes from, from the X-IAG-App header every
// IAG app sends; "" with the 400 written when there is none.
func changeApp(c *gin.Context) string {
	app := strings.ToLower(strings.TrimSpace(c.GetHeader("X-IAG-App")))
	if !appSlug.MatchString(app) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "send the X-IAG-App header naming the app"})
		return ""
	}
	return app
}

// clip trims text to n characters and hides database ids: a trail is read by
// people.
func clip(s string, n int) string {
	s = strings.TrimSpace(uuidRe.ReplaceAllString(strings.ToValidUTF8(s, ""), "…"))
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n-1]) + "…"
	}
	return s
}

// SaveMyAppChanges keeps the changes the person signed in made in another IAG
// app. The app's own server sends them after the save has succeeded. Who made
// them comes from the sign-in, and when from this service's clock.
func (a *API) SaveMyAppChanges(c *gin.Context) {
	app := changeApp(c)
	if app == "" {
		return
	}
	var body struct {
		Changes []struct {
			Action  string `json:"action"`
			Module  string `json:"module"`
			Entity  string `json:"entity"`
			Label   string `json:"label"`
			Details string `json:"details"`
		} `json:"changes"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.Changes) == 0 || len(body.Changes) > maxAppChanges {
		c.JSON(http.StatusBadRequest, gin.H{"error": "send {\"changes\": [...]}, 1 to 50 at a time"})
		return
	}
	claims, ok := appmw.PlatformClaims(c)
	if !ok || strings.TrimSpace(claims.Subject) == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in required"})
		return
	}
	name, email := callerLabel(c)
	changes := make([]store.AppChange, 0, len(body.Changes))
	for _, ch := range body.Changes {
		action := clip(ch.Action, 60)
		if action == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "every change needs an action"})
			return
		}
		changes = append(changes, store.AppChange{
			UserID: strings.TrimSpace(claims.Subject), UserName: name, UserEmail: email,
			Action: action, Module: clip(ch.Module, 80), Entity: clip(ch.Entity, 80),
			RecordLabel: clip(ch.Label, 200), Details: clip(ch.Details, 1000),
		})
	}
	if err := a.Store.AddAppChanges(c.Request.Context(), app, changes); err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"ok": true, "saved": len(changes)})
}

// ListAppChanges is the calling app's change history, newest first: all of it
// for admins (erp.admin.read), a person's own changes for everyone else.
func (a *API) ListAppChanges(c *gin.Context) {
	app := changeApp(c)
	if app == "" {
		return
	}
	f := store.AppChangeFilter{
		App: app, Search: c.Query("q"), User: c.Query("user"),
		Module: c.Query("module"), Action: c.Query("action"), Limit: queryInt(c, "limit", 200),
	}
	var ok bool
	if f.From, ok = changeTime(c.Query("from"), false); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from is a date or a time"})
		return
	}
	if f.To, ok = changeTime(c.Query("to"), true); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "to is a date or a time"})
		return
	}
	scope := "all"
	if !appmw.AllowsPermission(c, "erp.admin.read") {
		claims, signedIn := appmw.PlatformClaims(c)
		if !signedIn || strings.TrimSpace(claims.Subject) == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in required"})
			return
		}
		f.OnlyUserID, scope = strings.TrimSpace(claims.Subject), "own"
	}
	items, err := a.Store.ListAppChanges(c.Request.Context(), f)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "scope": scope})
}

// kampala is the working day a bare date means.
var kampala = time.FixedZone("EAT", 3*60*60)

// changeTime reads a day (all of it, when it ends a range) or a full time.
func changeTime(s string, end bool) (time.Time, bool) {
	if s = strings.TrimSpace(s); s == "" {
		return time.Time{}, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	t, err := time.ParseInLocation("2006-01-02", s, kampala)
	if err != nil {
		return time.Time{}, false
	}
	if end {
		t = t.AddDate(0, 0, 1)
	}
	return t, true
}
