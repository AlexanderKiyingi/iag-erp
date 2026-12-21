package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// Payroll endpoints.
//
// The lifecycle is compute → approve → post, and each step is a separate call
// by design: the person who computes a payroll must not be the person who
// releases it, and a single "run payroll" button cannot express that.

func writePayrollError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrSelfApproval):
		c.JSON(http.StatusForbidden, gin.H{
			"error": "payroll must be approved by someone other than its preparer",
			"code":  "self_approval",
		})
	case errors.Is(err, store.ErrUnknownTaxTable):
		c.JSON(http.StatusBadRequest, gin.H{"error": "that PAYE table does not exist", "code": "unknown_tax_table"})
	case errors.Is(err, store.ErrRunNotDraft):
		c.JSON(http.StatusConflict, gin.H{"error": "run is no longer a draft", "code": "not_draft"})
	case errors.Is(err, store.ErrRunNotApproved):
		c.JSON(http.StatusConflict, gin.H{"error": "run is not approved", "code": "not_approved"})
	case errors.Is(err, store.ErrPeriodAlreadyPosted):
		c.JSON(http.StatusConflict, gin.H{
			"error": "a payroll run for this period has already been posted",
			"code":  "period_posted",
		})
	case errors.Is(err, store.ErrExternalRunConflict):
		c.JSON(http.StatusConflict, gin.H{
			"error": "a payroll run computed by this service already exists for this period",
			"code":  "computed_run_exists",
		})
	case errors.Is(err, store.ErrPayslipNotBalanced):
		// Naming the employee matters: the caller has to find the one slip that
		// does not add up, and a generic 400 sends them through the whole run.
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": "payslip_unbalanced"})
	default:
		writeStoreError(c, err)
	}
}

// callerEmployeeNo is who the caller is as an employee. Payroll records both
// the preparer and the approver, and an unlinked platform user cannot be either
// — an approval attributed to nobody is not an approval.
func (a *API) callerEmployeeNo(c *gin.Context) (string, bool) {
	if no := a.resolveCallerEmployeeNo(c); no != "" {
		return no, true
	}
	c.JSON(http.StatusForbidden, gin.H{
		"error": "your platform user is not linked to an employee record",
		"code":  "employee_link_required",
	})
	return "", false
}

// resolveCallerEmployeeNo is the same lookup without the rejection, for callers
// that record who acted but do not require it — a leave decision is still valid
// when the approver's login was never linked to an employee record, it is just
// less well attributed.
func (a *API) resolveCallerEmployeeNo(c *gin.Context) string {
	if sc, err := a.scope(c); err == nil && sc.EmployeeNo != "" {
		return sc.EmployeeNo
	}
	// An unrestricted scope carries no identity of its own, so resolve the
	// caller's employee record directly.
	if userID, ok := appmw.UserID(c); ok {
		if emp, err := a.Store.GetEmployeeByUserID(c.Request.Context(), userID); err == nil {
			return emp.EmployeeNo
		}
	}
	return ""
}

func (a *API) ListPayrollRuns(c *gin.Context) {
	items, err := a.Store.ListPayrollRuns(c.Request.Context(),
		c.Query("period"), c.Query("status"),
		queryInt(c, "limit", 50), queryInt(c, "offset", 0))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (a *API) GetPayrollRun(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	item, err := a.Store.GetPayrollRun(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (a *API) CreatePayrollRun(c *gin.Context) {
	preparer, ok := a.callerEmployeeNo(c)
	if !ok {
		return
	}
	var body struct {
		Period   string         `json:"period"`
		Currency string         `json:"currency"`
		Notes    string         `json:"notes"`
		Attrs    map[string]any `json:"attrs"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Period == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "period is required (YYYY-MM)"})
		return
	}
	item, err := a.Store.CreatePayrollRun(c.Request.Context(), body.Period, body.Currency, preparer, body.Notes, body.Attrs)
	if err != nil {
		writePayrollError(c, err)
		return
	}
	c.JSON(http.StatusCreated, item)
}

// RecordExternalPayrollRun stores a payroll another engine computed.
//
// Guarded by erp.run_payroll, the same grant as computing one here: submitting
// a payroll *is* preparing a run, whoever did the arithmetic. A separate
// codename would need registering, granting and whitelisting for an act the
// existing permission already names correctly.
//
// The run lands as a draft, so approving and posting it are unchanged — a
// different person still has to approve, and posting still needs
// erp.post_payroll. Separation of duties must not be bypassable by choosing a
// different endpoint.
func (a *API) RecordExternalPayrollRun(c *gin.Context) {
	preparer, ok := a.callerEmployeeNo(c)
	if !ok {
		return
	}
	var body store.ExternalRunInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	run, skipped, err := a.Store.RecordExternalPayrollRun(c.Request.Context(), body, preparer)
	if err != nil {
		writePayrollError(c, err)
		return
	}
	// `skipped` is named rather than folded away: a payroll that covered fewer
	// people than the caller sent must not read as a complete one.
	c.JSON(http.StatusCreated, gin.H{"run": run, "skipped": skipped})
}

// GetTaxTable says which PAYE table payroll uses: what Finance last set, and
// which table that gives for ?period=YYYY-MM (default: this month). Finance
// defines it; nobody here chooses.
func (a *API) GetTaxTable(c *gin.Context) {
	end := time.Now().UTC()
	if p := c.Query("period"); p != "" {
		_, e, err := store.PeriodBounds(p)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "period must be YYYY-MM"})
			return
		}
		end = e
	}
	ctx := c.Request.Context()
	set, err := a.Store.GetTaxTableSetting(ctx)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	choice, err := a.Store.TaxTableFor(ctx, store.PayrollScheme, end)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"tax_table": choice.Table, "tax_table_default": choice.Default,
		"source": choice.Source, "read_at": choice.ReadAt, "setting": set,
	})
}

// ReceiveTaxTable is Finance sending the PAYE table it defined. Only Finance's
// service sign-in reaches it. An empty tax_table clears the setting (the pay
// date rule applies again).
func (a *API) ReceiveTaxTable(c *gin.Context) {
	var body struct {
		TaxTable      string     `json:"tax_table"`
		EffectiveFrom *string    `json:"effective_from"`
		SetBy         string     `json:"set_by"`
		SetAt         *time.Time `json:"set_at"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	item, err := a.Store.SetTaxTableSetting(c.Request.Context(), store.PayrollTaxTableSetting{
		TaxTable: body.TaxTable, EffectiveFrom: body.EffectiveFrom, SetBy: body.SetBy, SetAt: body.SetAt,
	})
	if err != nil {
		writePayrollError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (a *API) ApprovePayrollRun(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	approver, ok := a.callerEmployeeNo(c)
	if !ok {
		return
	}
	item, err := a.Store.ApprovePayrollRun(c.Request.Context(), id, approver)
	if err != nil {
		writePayrollError(c, err)
		return
	}
	a.notifyPayrollApproved(c, item)
	c.JSON(http.StatusOK, item)
}

// notifyPayrollApproved tells whoever prepared the run that it cleared
// approval, so they know it is ready to post. Best effort — the approval is
// committed and must not fail on a notification problem.
func (a *API) notifyPayrollApproved(c *gin.Context, run *store.PayrollRun) {
	if a.Notify == nil || !a.Notify.Enabled() || run == nil {
		return
	}
	if run.CreatedByEmployeeNo == nil || strings.TrimSpace(*run.CreatedByEmployeeNo) == "" {
		return
	}
	ctx := c.Request.Context()
	emp, err := a.Store.GetEmployee(ctx, strings.TrimSpace(*run.CreatedByEmployeeNo))
	if err != nil || emp == nil || emp.Email == nil || strings.TrimSpace(*emp.Email) == "" {
		return
	}
	_ = a.Notify.PublishEmail(ctx, "erp.payroll:"+run.ID.String()+":approved",
		strings.TrimSpace(*emp.Email), "approval.decision", map[string]string{
			"Title": "Payroll run approved: " + run.RunRef,
			"Body": "Payroll run " + run.RunRef + " for " + run.Period + " (" +
				strconv.Itoa(run.EmployeeCount) + " employees, net " +
				strconv.FormatFloat(run.Net, 'f', 2, 64) + " " + run.Currency +
				") was approved and is ready to post.",
		})
}

func (a *API) PostPayrollRun(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	item, err := a.Store.PostPayrollRun(c.Request.Context(), id)
	if err != nil {
		writePayrollError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (a *API) CancelPayrollRun(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	item, err := a.Store.CancelPayrollRun(c.Request.Context(), id)
	if err != nil {
		writePayrollError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (a *API) ListPayslips(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	sc, ok := a.requireScope(c)
	if !ok {
		return
	}
	items, err := a.Store.ListPayslips(c.Request.Context(), id, sc.Filter())
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// ListEmployeePayslips is the self-service payslip history: an employee's own
// posted payslips, readable without any sight of the run they came from.
func (a *API) ListEmployeePayslips(c *gin.Context) {
	employeeNo := c.Param("employee_no")
	if !a.requireSelfOrUnrestricted(c, employeeNo) {
		return
	}
	items, err := a.Store.ListEmployeePayslips(c.Request.Context(), employeeNo, queryInt(c, "limit", 24))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (a *API) ListPayComponentDefinitions(c *gin.Context) {
	items, err := a.Store.ListPayComponentDefinitions(c.Request.Context())
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (a *API) ListEmployeePayComponents(c *gin.Context) {
	employeeNo := c.Param("employee_no")
	if !a.requireSelfOrUnrestricted(c, employeeNo) {
		return
	}
	items, err := a.Store.ListEmployeePayComponents(c.Request.Context(), employeeNo)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (a *API) AssignPayComponent(c *gin.Context) {
	if !a.requireUnrestricted(c) {
		return
	}
	var body store.AssignPayComponentInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	item, err := a.Store.AssignPayComponent(c.Request.Context(), c.Param("employee_no"), body)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusCreated, item)
}

func (a *API) EndPayComponent(c *gin.Context) {
	if !a.requireUnrestricted(c) {
		return
	}
	id, err := uuid.Parse(c.Param("component_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid component id"})
		return
	}
	effectiveTo := time.Now().UTC().Truncate(24 * time.Hour)
	if raw := c.Query("effective_to"); raw != "" {
		parsed, err := time.Parse("2006-01-02", raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "effective_to must be YYYY-MM-DD"})
			return
		}
		effectiveTo = parsed
	}
	if err := a.Store.EndPayComponent(c.Request.Context(), id, effectiveTo); err != nil {
		writeStoreError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
