package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

const (
	permChangePayee     = "erp.change_payee_accounts"
	permChangePayeeSite = "erp.change_payee_accounts_site"
)

// payeeScope is how far the caller may enter details: central HR (the change
// permission) is unscoped; a holder of only the site permission is limited to
// the sites assigned to them.
func (a *API) payeeScope(c *gin.Context, me string) (store.PayeeScope, bool) {
	if appmw.AllowsPermission(c, permChangePayee) {
		return store.UnscopedPayee, true
	}
	sites, err := a.Store.PayeeSitesOf(c.Request.Context(), me)
	if err != nil {
		writeStoreError(c, err)
		return store.PayeeScope{}, false
	}
	return store.PayeeScope{Scoped: true, Sites: sites}, true
}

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
	items, err := a.Store.ListPayeeAccounts(c.Request.Context(), "", "", c.Query("status"))
	answerItems(c, items, err)
}

// EmployeePayeeAccounts is one person's details with their history, masked.
func (a *API) EmployeePayeeAccounts(c *gin.Context) {
	items, err := a.Store.ListPayeeAccounts(c.Request.Context(), "employee", c.Param("employee_no"), "")
	if err == nil && len(items) == 0 {
		if _, err := a.Store.GetEmployee(c.Request.Context(), c.Param("employee_no")); err != nil {
			writeStoreError(c, err)
			return
		}
	}
	answerItems(c, items, err)
}

// CasualPayeeAccounts is a casual worker's details with their history, masked.
func (a *API) CasualPayeeAccounts(c *gin.Context) {
	items, err := a.Store.ListPayeeAccounts(c.Request.Context(), "casual", c.Param("worker_no"), "")
	if err == nil && len(items) == 0 {
		if !a.Store.CasualExists(c.Request.Context(), c.Param("worker_no")) {
			writeStoreError(c, store.ErrNotFound)
			return
		}
	}
	answerItems(c, items, err)
}

// EnterCasualPayeeAccount records details for a casual worker; they wait for a
// second person to confirm them, like a staff member's.
func (a *API) EnterCasualPayeeAccount(c *gin.Context) {
	var body store.PayeeAccountInput
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	scope, ok := a.payeeScope(c, me)
	if !ok {
		return
	}
	item, err := a.Store.EnterCasualPayeeAccount(c.Request.Context(), c.Param("worker_no"), body, me, scope)
	answer(c, item, err)
}

// ListPayeeBatches lists casual lists, waiting or decided.
func (a *API) ListPayeeBatches(c *gin.Context) {
	items, err := a.Store.ListPayeeBatches(c.Request.Context(), c.Query("status"))
	answerItems(c, items, err)
}

// SubmitPayeeBatch enters a site's list of casual workers' details.
func (a *API) SubmitPayeeBatch(c *gin.Context) {
	var body store.PayeeBatchInput
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	scope, ok := a.payeeScope(c, me)
	if !ok {
		return
	}
	item, err := a.Store.SubmitPayeeBatch(c.Request.Context(), body, me, scope)
	answer(c, item, err)
}

// PayeeBatch is one list with its entries, masked.
func (a *API) PayeeBatch(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	item, err := a.Store.PayeeBatchDetail(c.Request.Context(), id)
	answer(c, item, err)
}

// ReviewPayeeBatch shows the confirmer every waiting entry with its whole number.
func (a *API) ReviewPayeeBatch(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.ReviewPayeeBatch(c.Request.Context(), id, me)
	if err != nil {
		writeLifecycleError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, item)
}

// DecidePayeeBatch confirms a whole list, sending single entries back if asked.
func (a *API) DecidePayeeBatch(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Approve *bool  `json:"approve" binding:"required"`
		Note    string `json:"note"`
		// SharedReason covers every entry whose number somebody else holds;
		// SharedReasons gives one entry its own.
		SharedReason  string                      `json:"sharedReason"`
		SharedReasons []store.PayeeSharedReason   `json:"sharedReasons"`
		Rejected      []store.PayeeBatchRejection `json:"rejected"`
	}
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.DecidePayeeBatch(c.Request.Context(), id, *body.Approve, body.Note, body.SharedReason, body.SharedReasons, body.Rejected, me)
	answer(c, item, err)
}

// WithdrawPayeeBatch takes back a list still waiting.
func (a *API) WithdrawPayeeBatch(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	scope, ok := a.payeeScope(c, me)
	if !ok {
		return
	}
	item, err := a.Store.WithdrawPayeeBatch(c.Request.Context(), id, me, scope)
	answer(c, item, err)
}

// ImportCasualMobileMoney is the one-off: the free text on casual workers'
// records becomes a list waiting to be confirmed. Nothing is confirmed.
func (a *API) ImportCasualMobileMoney(c *gin.Context) {
	var body struct {
		Site string `json:"site"`
	}
	if c.Request.ContentLength > 0 && !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.ImportCasualMobileMoney(c.Request.Context(), body.Site, me)
	answer(c, item, err)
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
		// SharedReason is needed to confirm a number somebody else holds.
		SharedReason string `json:"sharedReason"`
	}
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.DecidePayeeAccount(c.Request.Context(), id, *body.Approve, body.Note, body.SharedReason, me)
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
	scope, ok := a.payeeScope(c, me)
	if !ok {
		return
	}
	item, err := a.Store.WithdrawPayeeAccount(c.Request.Context(), id, me, scope)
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

// SharedPayeeNumbers lists every number held by two or more people, masked,
// with who holds it and why each was confirmed. For confirmers.
func (a *API) SharedPayeeNumbers(c *gin.Context) {
	items, err := a.Store.SharedPayeeNumbers(c.Request.Context())
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// ListPayeeSites lists who may enter casual workers' details for which sites.
func (a *API) ListPayeeSites(c *gin.Context) {
	items, err := a.Store.ListPayeeSites(c.Request.Context(), "")
	answerItems(c, items, err)
}

// EmployeePayeeSites is one person's sites.
func (a *API) EmployeePayeeSites(c *gin.Context) {
	items, err := a.Store.ListPayeeSites(c.Request.Context(), c.Param("employee_no"))
	if err == nil && len(items) == 0 {
		if _, err := a.Store.GetEmployee(c.Request.Context(), c.Param("employee_no")); err != nil {
			writeStoreError(c, err)
			return
		}
		items = []store.PayeeSiteAssignment{{EmployeeNo: c.Param("employee_no"), Sites: []store.PayeeSite{}}}
	}
	answerItems(c, items, err)
}

// SetPayeeSites replaces a person's sites (central HR).
func (a *API) SetPayeeSites(c *gin.Context) {
	var body struct {
		Sites []string `json:"sites"`
	}
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := a.Store.SetPayeeSites(c.Request.Context(), c.Param("employee_no"), body.Sites, me)
	answer(c, item, err)
}
