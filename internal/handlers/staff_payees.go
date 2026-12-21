package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/store"
)

// Where staff money is paid to (decision 2026-12-22; migration 037). HR keeps
// each person's bank or mobile-money details, entered by one person and
// confirmed by another. Every answer here shows the account number masked to
// its last four, except the confirmer's review; Finance reads the confirmed
// sets, whole, with its own service sign-in (see the router).

// PayeeStatus tells the HR app whether Finance can read what is confirmed.
func (a *API) PayeeStatus(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"sync_enabled": a.Store.StaffPayeeSync()})
}

// ListPayeeAccounts lists details by status (waiting, confirmed...), masked.
func (a *API) ListPayeeAccounts(c *gin.Context) {
	items, err := a.Store.ListPayeeAccounts(c.Request.Context(), "", c.Query("status"))
	answerItems(c, items, err)
}

// EmployeePayeeAccounts is one person's details with their history, masked.
func (a *API) EmployeePayeeAccounts(c *gin.Context) {
	items, err := a.Store.ListPayeeAccounts(c.Request.Context(), c.Param("employee_no"), "")
	if err == nil && len(items) == 0 {
		if _, err := a.Store.GetEmployee(c.Request.Context(), c.Param("employee_no")); err != nil {
			writeStoreError(c, err)
			return
		}
	}
	answerItems(c, items, err)
}

// EnterPayeeAccount records details for a person; they wait for a second
// person to confirm them.
func (a *API) EnterPayeeAccount(c *gin.Context) {
	var body store.PayeeAccountInput
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.EnterPayeeAccount(c.Request.Context(), c.Param("employee_no"), body, me)
	answer(c, item, err)
}

// ReviewPayeeAccount shows the confirmer the whole number to check.
func (a *API) ReviewPayeeAccount(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.ReviewPayeeAccount(c.Request.Context(), id, me)
	if err != nil {
		writeLifecycleError(c, err)
		return
	}
	// The number is never cached by a browser or a proxy.
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, item)
}

// DecidePayeeAccount confirms details, or sends them back with a reason.
func (a *API) DecidePayeeAccount(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Approve *bool  `json:"approve" binding:"required"`
		Note    string `json:"note"`
	}
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.DecidePayeeAccount(c.Request.Context(), id, *body.Approve, body.Note, me)
	answer(c, item, err)
}

// WithdrawPayeeAccount takes back details still waiting.
func (a *API) WithdrawPayeeAccount(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.WithdrawPayeeAccount(c.Request.Context(), id, me)
	answer(c, item, err)
}

// RetirePayeeAccount stops paying to confirmed details.
func (a *API) RetirePayeeAccount(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.RetirePayeeAccount(c.Request.Context(), id, body.Note, me)
	answer(c, item, err)
}

// ResendPayeeAccounts is the one-time backfill: every confirmed set is offered
// to Finance again.
func (a *API) ResendPayeeAccounts(c *gin.Context) {
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	n, err := a.Store.ResendPayeeAccounts(c.Request.Context(), me)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "resent": n, "sync_enabled": a.Store.StaffPayeeSync()})
}

// FinancePayees is what Finance reads: confirmed details after ?after=, whole,
// for Finance's own sign-in only.
func (a *API) FinancePayees(c *gin.Context) {
	after, ok := parseAfter(c)
	if !ok {
		return
	}
	items, err := a.Store.FinancePayees(c.Request.Context(), after, queryInt(c, "limit", 200))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"items": items, "enabled": a.Store.StaffPayeeSync()})
}

func parseAfter(c *gin.Context) (int64, bool) {
	after, err := strconv.ParseInt(c.DefaultQuery("after", "0"), 10, 64)
	if err != nil || after < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "after must be a number"})
		return 0, false
	}
	return after, true
}
