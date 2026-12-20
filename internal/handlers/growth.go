package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// KPIs, policies, signatures and reminders.

// signerEmployeeNo is the caller's own staff record. A login HR has not linked
// yet is matched on its email, which is how the HR app finds a person too.
func (a *API) signerEmployeeNo(c *gin.Context) (string, error) {
	if no := a.resolveCallerEmployeeNo(c); no != "" {
		return no, nil
	}
	claims, ok := appmw.PlatformClaims(c)
	if !ok || !claims.IsUser() || strings.TrimSpace(claims.Email) == "" {
		return "", nil
	}
	return a.Store.UnlinkedEmployeeNoByEmail(c.Request.Context(), claims.Email)
}

func (a *API) requireSigner(c *gin.Context) (string, bool) {
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return "", false
	}
	if no == "" {
		c.JSON(http.StatusForbidden, gin.H{
			"error": "your sign-in is not matched to a staff record",
			"code":  "employee_link_required",
		})
		return "", false
	}
	return no, true
}

func (a *API) UpdateApplication(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Rating *int    `json:"rating"`
		Source *string `json:"source"`
	}
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	item, err := a.Store.UpdateApplication(c.Request.Context(), id, body.Rating, body.Source)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

// ---------------------------------------------------------------------------
// KPIs
// ---------------------------------------------------------------------------

func (a *API) ListKPIs(c *gin.Context) {
	sc, ok := a.requireScope(c)
	if !ok {
		return
	}
	a.writeKPIs(c, c.Query("employee_no"), sc.Filter())
}

func (a *API) MyKPIs(c *gin.Context) {
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if no == "" {
		c.JSON(http.StatusOK, gin.H{"items": []any{}, "score": nil})
		return
	}
	a.writeKPIs(c, no, nil)
}

// writeKPIs answers with the KPIs, and the weighted score when they are all
// one person's.
func (a *API) writeKPIs(c *gin.Context, employeeNo string, restrictTo []string) {
	items, err := a.Store.ListKPIs(c.Request.Context(), employeeNo, restrictTo)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	var score *float64
	if employeeNo != "" {
		score = store.KPIScore(items)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "score": score})
}

func (a *API) CreateKPI(c *gin.Context) {
	var body store.KPIInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !a.requireEmployeeInScope(c, body.EmployeeNo) {
		return
	}
	item, err := a.Store.CreateKPI(c.Request.Context(), body)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusCreated, item)
}

// kpiInScope parses the id and checks the caller may act on whose KPI it is.
func (a *API) kpiInScope(c *gin.Context) (uuid.UUID, bool) {
	id, ok := parseID(c, "id")
	if !ok {
		return id, false
	}
	k, err := a.Store.GetKPI(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return id, false
	}
	return id, a.requireEmployeeInScope(c, k.EmployeeNo)
}

func (a *API) UpdateKPI(c *gin.Context) {
	id, ok := a.kpiInScope(c)
	if !ok {
		return
	}
	var body store.KPIInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	item, err := a.Store.UpdateKPI(c.Request.Context(), id, body)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (a *API) RecordKPIReading(c *gin.Context) {
	id, ok := a.kpiInScope(c)
	if !ok {
		return
	}
	var body struct {
		Period string   `json:"period"`
		Value  *float64 `json:"value"`
		Note   string   `json:"note"`
	}
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// A missing figure is not a zero.
	if body.Value == nil {
		writeStoreError(c, store.ErrBadInput)
		return
	}
	item, err := a.Store.RecordKPIReading(c.Request.Context(), id, body.Period, *body.Value, body.Note,
		a.resolveCallerEmployeeNo(c))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

// ---------------------------------------------------------------------------
// Policies
// ---------------------------------------------------------------------------

func (a *API) ListPolicies(c *gin.Context) {
	items, err := a.Store.ListPolicies(c.Request.Context())
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (a *API) GetPolicy(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	item, err := a.Store.GetPolicy(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	signers, err := a.Store.ListPolicySigners(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"policy": item, "signers": signers})
}

func (a *API) CreatePolicy(c *gin.Context) {
	if !a.requireUnrestricted(c) {
		return
	}
	var body store.PolicyInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	item, err := a.Store.CreatePolicy(c.Request.Context(), body)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusCreated, item)
}

func (a *API) UpdatePolicy(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok || !a.requireUnrestricted(c) {
		return
	}
	var body store.PolicyInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	item, err := a.Store.UpdatePolicy(c.Request.Context(), id, body)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

// SignPolicy signs for the caller, and nobody else.
func (a *API) SignPolicy(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Revision int `json:"revision"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	no, ok := a.requireSigner(c)
	if !ok {
		return
	}
	if err := a.Store.SignPolicy(c.Request.Context(), id, body.Revision, no); err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"signed": true})
}

// ---------------------------------------------------------------------------
// Signing reviews
// ---------------------------------------------------------------------------

// MySignOffs is what is waiting for the caller's signature.
func (a *API) MySignOffs(c *gin.Context) {
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if no == "" {
		c.JSON(http.StatusOK, gin.H{"policies": []any{}, "reviews": []any{}})
		return
	}
	policies, err := a.Store.PoliciesToSign(c.Request.Context(), no)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	reviews, err := a.Store.ReviewsToSign(c.Request.Context(), no)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"policies": policies, "reviews": reviews})
}

func (a *API) SignReview(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Party   string `json:"party"`
		Comment string `json:"comment"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	a.signReview(c, id, body.Party, body.Comment)
}

func (a *API) signReview(c *gin.Context, id uuid.UUID, party, comment string) {
	if party == store.PartyHR && !appmw.AllowsPermission(c, "erp.manage_performance") {
		writeStoreError(c, store.ErrForbidden)
		return
	}
	no, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.SignReview(c.Request.Context(), id, party, no, comment)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

// ---------------------------------------------------------------------------
// Reminders
// ---------------------------------------------------------------------------

// sendReminder answers 503 when email is not set up, rather than reporting a
// reminder nobody will get.
func (a *API) sendReminder(c *gin.Context, build func() (store.Reminder, error)) {
	if a.Notify == nil || !a.Notify.Enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "reminder emails are not switched on (KAFKA_BROKERS)",
			"code":  "reminders_off",
		})
		return
	}
	r, err := build()
	if err != nil {
		writeStoreError(c, err)
		return
	}
	link := ""
	if a.Cfg.HRAppURL != "" {
		link = a.Cfg.HRAppURL + "/me"
	}
	result, err := a.Store.SendReminder(c.Request.Context(), a.Notify, r, link, a.resolveCallerEmployeeNo(c))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if result.Failed > 0 && result.Sent == 0 {
		c.JSON(http.StatusBadGateway, gin.H{"error": "the reminder could not be sent", "code": "reminder_failed"})
		return
	}
	c.JSON(http.StatusOK, result)
}

func (a *API) RemindReview(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	review, err := a.Store.GetReview(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if !a.requireEmployeeInScope(c, review.EmployeeNo) {
		return
	}
	a.sendReminder(c, func() (store.Reminder, error) { return a.Store.ReviewReminder(c.Request.Context(), id) })
}

func (a *API) RemindPolicy(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok || !a.requireUnrestricted(c) {
		return
	}
	a.sendReminder(c, func() (store.Reminder, error) { return a.Store.PolicyReminder(c.Request.Context(), id) })
}

func (a *API) RemindDocuments(c *gin.Context) {
	no := c.Param("employee_no")
	if !a.requireEmployeeInScope(c, no) {
		return
	}
	var body struct {
		Missing []string `json:"missing"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	a.sendReminder(c, func() (store.Reminder, error) {
		return a.Store.DocumentReminder(c.Request.Context(), no, body.Missing)
	})
}
