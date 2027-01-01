package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// The HR app's settings and form drafts. The answers keep the shape the app
// already reads ({data, revision} and {ok, data}), so its routes only forward.

// ListAppSettings is every stored setting, for anyone signed in to the app.
func (a *API) ListAppSettings(c *gin.Context) {
	items, err := a.Store.ListAppSettings(c.Request.Context())
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": items})
}

// GetAppSetting is one setting; one never saved answers data null.
func (a *API) GetAppSetting(c *gin.Context) {
	item, err := a.Store.GetAppSetting(c.Request.Context(), c.Param("name"))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	var data any
	if len(item.Value) > 0 {
		data = item.Value
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": data, "revision": item.RevisionText()})
}

// PutAppSetting saves one setting: {value, expectedRevision?}. A stale
// revision answers 409 REVISION_CONFLICT with the setting as it now stands.
func (a *API) PutAppSetting(c *gin.Context) {
	var body struct {
		Value            json.RawMessage `json:"value"`
		ExpectedRevision string          `json:"expectedRevision"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	saved, err := a.Store.PutAppSetting(c.Request.Context(), c.Param("name"), body.Value, body.ExpectedRevision, settingAuthor(c))
	if errors.Is(err, store.ErrRevisionConflict) {
		var data any
		if len(saved.Value) > 0 {
			data = saved.Value
		}
		c.JSON(http.StatusConflict, gin.H{
			"ok": false, "error": "someone else changed this setting; it now shows their version",
			"code": "REVISION_CONFLICT", "revision": saved.RevisionText(), "data": data,
		})
		return
	}
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": saved.Value, "revision": saved.RevisionText()})
}

func settingAuthor(c *gin.Context) string {
	claims, ok := appmw.PlatformClaims(c)
	if !ok {
		return ""
	}
	if e := strings.TrimSpace(claims.Email); e != "" {
		return e
	}
	return claims.Subject
}

// draftOwner is whose drafts these are: the signed-in person, in the app they
// are using, so one app never lists another's. The HR app's drafts came first
// and carry no app. A service or a local run without sign-in owns none.
func draftOwner(c *gin.Context) string {
	claims, ok := appmw.PlatformClaims(c)
	if !ok || !claims.IsUser() {
		return ""
	}
	owner := strings.TrimSpace(claims.Subject)
	app := strings.ToLower(strings.TrimSpace(c.GetHeader("X-IAG-App")))
	if owner == "" || app == "" || app == "iag-hr" || !appSlug.MatchString(app) {
		return owner
	}
	return app + "/" + owner
}

// ListMyFormDrafts is the caller's drafts for ?module=&entity=.
func (a *API) ListMyFormDrafts(c *gin.Context) {
	items, err := a.Store.ListFormDrafts(c.Request.Context(), draftOwner(c), c.Query("module"), c.Query("entity"))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": items})
}

// SaveMyFormDraft creates or updates one of the caller's drafts.
func (a *API) SaveMyFormDraft(c *gin.Context) {
	owner := draftOwner(c)
	if owner == "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "drafts belong to a signed-in person"})
		return
	}
	var body struct {
		ID             string          `json:"id"`
		Module         string          `json:"module"`
		Entity         string          `json:"entity"`
		SourceRecordID string          `json:"sourceRecordId"`
		Title          string          `json:"title"`
		Data           json.RawMessage `json:"data"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	in := store.FormDraftInput{
		Module: body.Module, Entity: body.Entity, SourceRecordID: body.SourceRecordID, Title: body.Title, Data: body.Data,
	}
	if id := strings.TrimSpace(body.ID); id != "" {
		parsed, err := uuid.Parse(id)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid draft id"})
			return
		}
		in.ID = &parsed
	}
	item, err := a.Store.SaveFormDraft(c.Request.Context(), owner, in)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": item})
}

// DeleteMyFormDraft removes one of the caller's drafts.
func (a *API) DeleteMyFormDraft(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	if err := a.Store.DeleteFormDraft(c.Request.Context(), draftOwner(c), id); err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
