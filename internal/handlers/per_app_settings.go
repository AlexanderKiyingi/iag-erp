package handlers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// settingsAdmin is who may change each app's settings: that app's own
// administrators, by the permission only they hold. An app that keeps its
// settings in its own service (HR, Inventory, Lab, Logistics, Procurement,
// Finance, Contract Manager) is not listed, and an app not
// listed keeps no settings here. The X-IAG-App header only says which app is
// meant; without its permission it opens nothing.
var settingsAdmin = map[string]string{
	"iag-auditor":             "auditing.manage",
	"iag-crm":                 "admin.update",
	"iag-distribution":        "dms.admin.update",
	"iag-farmer-traceability": "traceability.delete_fieldagent",
	"iag-fleet":               "fleet.import_data",
	"iag-maintenance":         "mes.admin.write",
	"iag-production":          "production.change_config",
	"iag-project-manager":     "pm.admin",
	"iag-security":            "security.delete_records",
}

// settingsApp is the calling app, or "" with the answer written when this
// service keeps no settings for it.
func settingsApp(c *gin.Context) string {
	app := changeApp(c)
	if app != "" && settingsAdmin[app] == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "this service does not keep settings for " + app})
		return ""
	}
	return app
}

// ListPerAppSettings is every setting the calling app has stored, for anyone
// signed in to it.
func (a *API) ListPerAppSettings(c *gin.Context) {
	app := settingsApp(c)
	if app == "" {
		return
	}
	items, err := a.Store.ListPerAppSettings(c.Request.Context(), app)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": items})
}

// GetPerAppSetting is one of them; one never saved answers data null.
func (a *API) GetPerAppSetting(c *gin.Context) {
	app := settingsApp(c)
	if app == "" {
		return
	}
	item, err := a.Store.GetPerAppSetting(c.Request.Context(), app, c.Param("name"))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": settingValue(item), "revision": item.RevisionText()})
}

// PutPerAppSetting saves one: {value, expectedRevision?}. A stale revision
// answers 409 REVISION_CONFLICT with the setting as it now stands. The change
// goes on the app's own change history.
func (a *API) PutPerAppSetting(c *gin.Context) {
	app := settingsApp(c)
	if app == "" {
		return
	}
	if !appmw.AllowsPermission(c, settingsAdmin[app]) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only administrators of this app can change its settings."})
		return
	}
	var body struct {
		Value            json.RawMessage `json:"value"`
		ExpectedRevision string          `json:"expectedRevision"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := c.Param("name")
	saved, err := a.Store.PutPerAppSetting(c.Request.Context(), app, name, body.Value, body.ExpectedRevision, settingAuthor(c))
	if errors.Is(err, store.ErrRevisionConflict) {
		c.JSON(http.StatusConflict, gin.H{
			"ok": false, "error": "someone else changed this setting; it now shows their version",
			"code": "REVISION_CONFLICT", "revision": saved.RevisionText(), "data": settingValue(saved),
		})
		return
	}
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if claims, ok := appmw.PlatformClaims(c); ok {
		label := strings.ReplaceAll(name, "-", " ")
		change := store.AppChange{
			UserID: strings.TrimSpace(claims.Subject), UserEmail: strings.TrimSpace(claims.Email),
			Action: "Updated", Module: "Settings", Entity: "Settings", RecordLabel: strings.ToUpper(label[:1]) + label[1:],
		}
		if err := a.Store.AddAppChanges(c.Request.Context(), app, []store.AppChange{change}); err != nil {
			slog.Warn("setting change not on the app's history", "app", app, "setting", name, "err", err)
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": saved.Value, "revision": saved.RevisionText()})
}

func settingValue(item store.AppSetting) any {
	if len(item.Value) == 0 {
		return nil
	}
	return item.Value
}
