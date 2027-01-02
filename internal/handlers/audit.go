package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/store"
)

// Internal audit: the Auditor app's seven registers (store/audit.go).
// Reads need auditing.view or auditing.manage; changes need auditing.manage.
// There is no delete: records are closed, retired or reopened with a reason.

func auditModule(c *gin.Context) (string, bool) {
	m := c.Param("module")
	if !store.AuditRegister(m) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return "", false
	}
	return m, true
}

func writeAuditError(c *gin.Context, err error) {
	if msg, ok := store.AuditReason(err); ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	writeStoreError(c, err)
}

func auditActor(c *gin.Context) store.AuditActor {
	name, email := callerLabel(c)
	return store.AuditActor{Name: name, Email: email}
}

func (a *API) ListAudit(c *gin.Context) {
	m, ok := auditModule(c)
	if !ok {
		return
	}
	f := store.AuditListFilter{
		Search: c.Query("q"), Status: c.Query("status"),
		Limit: queryInt(c, "limit", 1000), Offset: queryInt(c, "offset", 0),
		Links: map[string]string{},
	}
	for _, k := range []string{"engagement", "finding", "recommendation", "control"} {
		f.Links[k] = c.Query(k)
	}
	page, err := a.Store.ListAudit(c.Request.Context(), m, f)
	if err != nil {
		writeAuditError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

func (a *API) GetAudit(c *gin.Context) {
	m, ok := auditModule(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	item, err := a.Store.GetAudit(c.Request.Context(), m, id)
	if err != nil {
		writeAuditError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (a *API) CreateAudit(c *gin.Context) {
	m, ok := auditModule(c)
	if !ok {
		return
	}
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "The request could not be read"})
		return
	}
	item, err := a.Store.CreateAudit(c.Request.Context(), m, body, auditActor(c))
	if err != nil {
		writeAuditError(c, err)
		return
	}
	c.JSON(http.StatusCreated, item)
}

func (a *API) UpdateAudit(c *gin.Context) {
	m, ok := auditModule(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "The request could not be read"})
		return
	}
	item, err := a.Store.UpdateAudit(c.Request.Context(), m, id, body, auditActor(c))
	if err != nil {
		writeAuditError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (a *API) AuditHistory(c *gin.Context) {
	m, ok := auditModule(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	items, err := a.Store.AuditHistory(c.Request.Context(), m, id)
	if err != nil {
		writeAuditError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}
