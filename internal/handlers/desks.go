package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// Staff requests, roster, casual workers, contracts and exits, safety, items,
// saved reports, and what everybody sees and does about themselves.

const (
	permHRDesk   = "erp.change_hr_records"
	permFinance  = "erp.post_payroll"
	permDirector = "erp.approve_payroll"
	permPay      = "erp.view_compensation"
)

// desk is which decisions the caller may take. Every decision is signed, so
// the store refuses one from a sign-in without a staff record; reading works.
func (a *API) desk(c *gin.Context) (store.Desk, bool) {
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return store.Desk{}, false
	}
	d := store.Desk{
		EmployeeNo: no, HR: appmw.AllowsPermission(c, permHRDesk), Finance: appmw.AllowsPermission(c, permFinance),
		Director: appmw.AllowsPermission(c, permDirector), Pay: appmw.AllowsPermission(c, permPay),
	}
	if no != "" {
		if d.Team, err = a.Store.TeamOf(c.Request.Context(), no); err != nil {
			writeStoreError(c, err)
			return d, false
		}
	}
	return d, true
}

// signedDesk is desk for an action, which needs a name to it.
func (a *API) signedDesk(c *gin.Context) (store.Desk, bool) {
	if _, ok := a.requireSigner(c); !ok {
		return store.Desk{}, false
	}
	return a.desk(c)
}

func bind(c *gin.Context, into any) bool {
	if err := c.ShouldBindJSON(into); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false
	}
	return true
}

// answer writes a result, {"ok": true} when there is nothing to return, or the
// reason it was refused.
func answer(c *gin.Context, item any, err error) {
	if err != nil {
		writeLifecycleError(c, err)
		return
	}
	if item == nil {
		item = gin.H{"ok": true}
	}
	c.JSON(http.StatusOK, item)
}

func answerItems(c *gin.Context, items any, err error) {
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func decodeFile(c *gin.Context, f *store.FileInput) bool {
	if f == nil {
		return true
	}
	mime, content, err := decodeDataURL(f.DataURL)
	if err != nil {
		writeStoreError(c, err)
		return false
	}
	f.MIME, f.Content, f.DataURL = mime, content, ""
	return true
}

// ---------------------------------------------------------------------------
// Settings and requests
// ---------------------------------------------------------------------------

// GetHRSettings is the settings in force and the changes waiting to be confirmed.
func (a *API) GetHRSettings(c *gin.Context) {
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	item, err := a.Store.SettingsWithPending(c.Request.Context(), no)
	answer(c, item, err)
}

// SaveHRSettings saves at once what HR may change alone; a change to the
// approval limits or the money rates waits for the director or Finance.
func (a *API) SaveHRSettings(c *gin.Context) {
	var body store.HRSettings
	if !a.requireUnrestricted(c) || !bind(c, &body) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		item, err := a.Store.ProposeHRSettings(c.Request.Context(), body, me)
		answer(c, item, err)
	}
}

func (a *API) ListSettingChanges(c *gin.Context) {
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	items, err := a.Store.ListSettingChanges(c.Request.Context(), no)
	answer(c, gin.H{"items": items}, err)
}

func (a *API) ActOnSettingChange(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	switch c.Param("action") {
	case "decide":
		var body struct {
			Approve *bool  `json:"approve" binding:"required"`
			Note    string `json:"note"`
		}
		if !bind(c, &body) {
			return
		}
		if d, ok := a.signedDesk(c); ok {
			item, err := a.Store.DecideSettingChange(c.Request.Context(), id, *body.Approve, body.Note, d)
			answer(c, item, err)
		}
	case "withdraw":
		if !appmw.AllowsPermission(c, permHRDesk) || !a.requireUnrestricted(c) {
			writeStoreError(c, store.ErrForbidden)
			return
		}
		if me, ok := a.requireSigner(c); ok {
			item, err := a.Store.WithdrawSettingChange(c.Request.Context(), id, me)
			answer(c, item, err)
		}
	default:
		writeStoreError(c, store.ErrNotFound)
	}
}

func (a *API) ListStaffRequests(c *gin.Context) {
	d, ok := a.desk(c)
	if !ok {
		return
	}
	items, err := a.Store.ListStaffRequests(c.Request.Context(), d, c.Query("mine") == "true")
	answerItems(c, items, err)
}

func (a *API) GetStaffRequest(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	d, ok := a.desk(c)
	if !ok {
		return
	}
	item, err := a.Store.GetStaffRequest(c.Request.Context(), id, d)
	answer(c, item, err)
}

func (a *API) CreateStaffRequest(c *gin.Context) {
	var body store.StaffRequestInput
	if !bind(c, &body) || !decodeFile(c, body.Receipt) {
		return
	}
	d, ok := a.signedDesk(c)
	if !ok {
		return
	}
	item, err := a.Store.CreateStaffRequest(c.Request.Context(), body, d)
	answer(c, item, err)
}

// ActOnStaffRequest covers decide, withdraw, accounts and recover, which differ
// only in what they need from the body.
func (a *API) ActOnStaffRequest(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	d, ok := a.signedDesk(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	switch c.Param("action") {
	case "decide":
		var body struct {
			Approve *bool  `json:"approve" binding:"required"`
			Note    string `json:"note"`
		}
		if bind(c, &body) {
			item, err := a.Store.DecideStaffRequest(ctx, id, *body.Approve, body.Note, d)
			answer(c, item, err)
		}
	case "withdraw":
		answer(c, nil, a.Store.WithdrawStaffRequest(ctx, id, d))
	case "accounts":
		var body store.TripAccountsInput
		if bind(c, &body) && decodeFile(c, body.Receipt) {
			item, err := a.Store.AccountForTrip(ctx, id, body, d)
			answer(c, item, err)
		}
	case "recover":
		item, err := a.Store.RecoverTrip(ctx, id, d)
		answer(c, item, err)
	case "reassign":
		var body struct {
			EmployeeNo string `json:"employee_no"`
			Note       string `json:"note"`
		}
		if bind(c, &body) && a.requireUnrestricted(c) {
			item, err := a.Store.ReassignStaffRequest(ctx, id, body.EmployeeNo, body.Note, d)
			answer(c, item, err)
		}
	default:
		writeStoreError(c, store.ErrNotFound)
	}
}

func (a *API) StaffRequestReceipt(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	d, ok := a.desk(c)
	if !ok {
		return
	}
	file, err := a.Store.StaffRequestReceipt(c.Request.Context(), id, d)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", file.Filename))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, file.MIME, file.Content)
}

func (a *API) PayStaffRequests(c *gin.Context) {
	var body struct {
		IDs    []uuid.UUID `json:"ids"`
		Method string      `json:"method"`
	}
	if !bind(c, &body) {
		return
	}
	if d, ok := a.signedDesk(c); ok {
		item, err := a.Store.PayStaffRequests(c.Request.Context(), body.IDs, body.Method, d)
		answer(c, item, err)
	}
}

func (a *API) ListVouchers(c *gin.Context) {
	items, err := a.Store.ListVouchers(c.Request.Context(), appmw.AllowsPermission(c, permPay))
	answerItems(c, items, err)
}

func (a *API) GetVoucher(c *gin.Context) {
	if id, ok := parseID(c, "id"); ok {
		item, err := a.Store.GetVoucher(c.Request.Context(), id, appmw.AllowsPermission(c, permPay))
		answer(c, item, err)
	}
}

// ---------------------------------------------------------------------------
// Roster
// ---------------------------------------------------------------------------

func (a *API) GetRoster(c *gin.Context) {
	d, ok := a.desk(c)
	if !ok {
		return
	}
	item, err := a.Store.Roster(c.Request.Context(), c.Query("week"), d)
	answer(c, item, err)
}

func (a *API) ChangeRoster(c *gin.Context) {
	var body struct {
		Week    string               `json:"week"`
		Changes []store.RosterChange `json:"changes"`
	}
	if !bind(c, &body) {
		return
	}
	d, ok := a.signedDesk(c)
	if !ok {
		return
	}
	var err error
	switch c.Param("action") {
	case "days":
		err = a.Store.SetRoster(c.Request.Context(), body.Changes, d)
	case "copy":
		err = a.Store.CopyRosterWeek(c.Request.Context(), body.Week, d)
	case "publish":
		err = a.Store.PublishRoster(c.Request.Context(), body.Week, d)
	default:
		err = store.ErrNotFound
	}
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if body.Week == "" && len(body.Changes) > 0 {
		body.Week = body.Changes[0].Date
	}
	item, err := a.Store.Roster(c.Request.Context(), body.Week, d)
	answer(c, item, err)
}

// ---------------------------------------------------------------------------
// Casual workers
// ---------------------------------------------------------------------------

// casualScope is what the caller sees of casual workers: rates only with the
// pay grant or as Finance (who pays the wages), and only their own departments
// when their HR access is limited.
func (a *API) casualScope(c *gin.Context) (store.CasualScope, bool) {
	sc, ok := a.requireScope(c)
	if !ok {
		return store.CasualScope{}, false
	}
	out := store.CasualScope{Pay: appmw.AllowsPermission(c, permPay) || appmw.AllowsPermission(c, permFinance), All: sc.Unrestricted}
	if !out.All {
		depts, err := a.Store.DepartmentsOf(c.Request.Context(), append([]string{sc.EmployeeNo}, sc.TeamNos...))
		if err != nil {
			writeStoreError(c, err)
			return out, false
		}
		out.Departments = depts
	}
	return out, true
}

func (a *API) ListCasuals(c *gin.Context) {
	if sc, ok := a.casualScope(c); ok {
		items, err := a.Store.ListCasuals(c.Request.Context(), sc)
		answerItems(c, items, err)
	}
}

func (a *API) SaveCasual(c *gin.Context) {
	var id *uuid.UUID
	if c.Param("id") != "" {
		parsed, ok := parseID(c, "id")
		if !ok {
			return
		}
		id = &parsed
	}
	var body store.CasualInput
	if !a.requireUnrestricted(c) || !bind(c, &body) {
		return
	}
	if sc, ok := a.casualScope(c); ok {
		item, err := a.Store.SaveCasual(c.Request.Context(), id, body, sc)
		answer(c, item, err)
	}
}

func (a *API) ActOnCasual(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok || !a.requireUnrestricted(c) {
		return
	}
	var body struct {
		LastDay    string `json:"last_day"`
		Reason     string `json:"reason"`
		EmployeeNo string `json:"employee_no"`
		Date       string `json:"date"`
		Until      string `json:"until"`
	}
	if !bind(c, &body) {
		return
	}
	var err error
	switch c.Param("action") {
	case "extend":
		if me, ok := a.requireSigner(c); ok {
			item, err := a.Store.ExtendCasual(c.Request.Context(), id, body.Until, body.Reason, me)
			answer(c, item, err)
		}
		return
	case "end":
		err = a.Store.EndCasual(c.Request.Context(), id, body.LastDay, body.Reason)
	case "convert":
		err = a.Store.ConvertCasual(c.Request.Context(), id, body.EmployeeNo)
	case "reopen":
		err = a.Store.ReopenCasualDay(c.Request.Context(), id, body.Date)
	default:
		err = store.ErrNotFound
	}
	answer(c, nil, err)
}

func (a *API) CasualSheet(c *gin.Context) {
	sc, ok := a.casualScope(c)
	if !ok {
		return
	}
	item, err := a.Store.CasualSheet(c.Request.Context(), c.Query("date"), sc)
	answerItems(c, item, err)
}

func (a *API) SaveCasualSheet(c *gin.Context) {
	var body struct {
		Date string                 `json:"date"`
		Rows []store.CasualDayInput `json:"rows"`
	}
	if !bind(c, &body) {
		return
	}
	no, ok := a.requireSigner(c)
	if !ok {
		return
	}
	if sc, ok := a.casualScope(c); ok {
		answer(c, nil, a.Store.SaveCasualSheet(c.Request.Context(), body.Date, body.Rows, no, sc))
	}
}

func (a *API) ApproveCasualSheet(c *gin.Context) {
	var body struct {
		Date string `json:"date"`
	}
	if !bind(c, &body) {
		return
	}
	no, ok := a.requireSigner(c)
	if !ok {
		return
	}
	if sc, ok := a.casualScope(c); ok {
		answer(c, nil, a.Store.ApproveCasualDay(c.Request.Context(), body.Date, no, sc))
	}
}

func (a *API) CasualWages(c *gin.Context) {
	if sc, ok := a.casualScope(c); ok {
		item, err := a.Store.CasualWages(c.Request.Context(), c.Query("up_to"), sc)
		answerItems(c, item, err)
	}
}

func (a *API) CasualDays(c *gin.Context) {
	if sc, ok := a.casualScope(c); ok {
		item, err := a.Store.CasualDaysBetween(c.Request.Context(), c.Query("from"), c.Query("to"), sc)
		answerItems(c, item, err)
	}
}

func (a *API) PayCasualWages(c *gin.Context) {
	var body struct {
		UpTo   string `json:"up_to"`
		Method string `json:"method"`
	}
	if !bind(c, &body) {
		return
	}
	if d, ok := a.signedDesk(c); ok {
		item, err := a.Store.PayCasualWages(c.Request.Context(), body.UpTo, body.Method, d)
		answer(c, item, err)
	}
}

// ---------------------------------------------------------------------------
// Contracts and leaving
// ---------------------------------------------------------------------------

func (a *API) ChangeEmployment(c *gin.Context) {
	no := c.Param("employee_no")
	var body store.EmploymentInput
	if !a.requireEmployeeInScope(c, no) || !bind(c, &body) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		answer(c, nil, a.Store.ChangeEmployment(c.Request.Context(), no, body, me))
	}
}

func (a *API) EmploymentHistory(c *gin.Context) {
	no := c.Param("employee_no")
	if a.requireEmployeeInScope(c, no) {
		items, err := a.Store.EmploymentHistory(c.Request.Context(), no)
		answerItems(c, items, err)
	}
}

func (a *API) PlanExit(c *gin.Context) {
	no := c.Param("employee_no")
	var body store.ExitInput
	if !a.requireEmployeeInScope(c, no) || !bind(c, &body) {
		return
	}
	if body.Reason == "Dismissal" {
		c.JSON(http.StatusConflict, gin.H{"error": "a dismissal goes through a disciplinary case and a second approval"})
		return
	}
	if me, ok := a.requireSigner(c); ok {
		answer(c, nil, a.Store.PlanExit(c.Request.Context(), no, body, me))
	}
}

func (a *API) CancelExit(c *gin.Context) {
	no := c.Param("employee_no")
	if !a.requireEmployeeInScope(c, no) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		answer(c, nil, a.Store.CancelExit(c.Request.Context(), no, me))
	}
}

func (a *API) ListExits(c *gin.Context) {
	if a.requireUnrestricted(c) {
		items, err := a.Store.ListExits(c.Request.Context())
		answerItems(c, items, err)
	}
}

// ---------------------------------------------------------------------------
// Cases
// ---------------------------------------------------------------------------

// handledCase is the caller's number, when the case is one they may handle: in
// their reach, and not about them.
func (a *API) handledCase(c *gin.Context, id uuid.UUID) (string, bool) {
	item, err := a.Store.GetCase(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return "", false
	}
	me, ok := a.caseCaller(c)
	if !ok {
		return "", false
	}
	if sameStaff(me, item.EmployeeNo) {
		refuseOwnCase(c)
		return "", false
	}
	return me, a.requireEmployeeInScope(c, item.EmployeeNo)
}

func (a *API) SendCaseNotice(c *gin.Context) {
	a.writeOnCase(c, func(id uuid.UUID, text, me string) error {
		return a.Store.SendCaseNotice(c.Request.Context(), id, text, me)
	})
}

func (a *API) RecordCaseReply(c *gin.Context) {
	a.writeOnCase(c, func(id uuid.UUID, text, me string) error {
		return a.Store.ReplyToCase(c.Request.Context(), id, text, me, false)
	})
}

func (a *API) writeOnCase(c *gin.Context, do func(id uuid.UUID, text, me string) error) {
	id, ok := parseID(c, "id")
	var body struct {
		Text string `json:"text"`
	}
	if !ok || !bind(c, &body) {
		return
	}
	if me, ok := a.handledCase(c, id); ok {
		answer(c, nil, do(id, body.Text, me))
	}
}

func (a *API) SuspendOnCase(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body store.SuspendInput
	if !ok || !bind(c, &body) {
		return
	}
	if me, ok := a.handledCase(c, id); ok {
		answer(c, nil, a.Store.Suspend(c.Request.Context(), id, body, me))
	}
}

func (a *API) ProposeDismissal(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body store.DismissInput
	if !ok || !bind(c, &body) {
		return
	}
	if me, ok := a.handledCase(c, id); ok {
		answer(c, nil, a.Store.ProposeDismissal(c.Request.Context(), id, body, me))
	}
}

func (a *API) ListSuspensions(c *gin.Context) {
	if _, ok := a.caseCaller(c); !ok {
		return
	}
	d, ok := a.desk(c)
	if !ok {
		return
	}
	sc, ok := a.requireScope(c)
	if !ok {
		return
	}
	items, err := a.Store.ListSuspensions(c.Request.Context(), d, sc.Unrestricted)
	answerItems(c, items, err)
}

func (a *API) EndSuspension(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body store.EndSuspensionInput
	if !ok || !bind(c, &body) {
		return
	}
	caseID, err := a.Store.SuspensionCase(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if me, ok := a.handledCase(c, caseID); ok {
		answer(c, nil, a.Store.EndSuspension(c.Request.Context(), id, body, me))
	}
}

func (a *API) ListDismissals(c *gin.Context) {
	if !a.requireUnrestricted(c) {
		return
	}
	if me, ok := a.caseCaller(c); ok {
		items, err := a.Store.ListDismissals(c.Request.Context(), me)
		answerItems(c, items, err)
	}
}

func (a *API) DecideDismissal(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		Approve   *bool  `json:"approve" binding:"required"`
		Note      string `json:"note"`
		Successor string `json:"successor_employee_no"`
	}
	if !ok || !bind(c, &body) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		answer(c, nil, a.Store.DecideDismissal(c.Request.Context(), id, *body.Approve, body.Note, body.Successor, me))
	}
}

// ---------------------------------------------------------------------------
// Safety and items
// ---------------------------------------------------------------------------

func (a *API) ListIncidents(c *gin.Context) {
	items, err := a.Store.ListIncidents(c.Request.Context(), "")
	answerItems(c, items, err)
}

func (a *API) CloseIncident(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		Fix      string `json:"fix"`
		DaysLost int    `json:"days_lost"`
	}
	if !ok || !bind(c, &body) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		answer(c, nil, a.Store.CloseIncident(c.Request.Context(), id, body.Fix, body.DaysLost, me))
	}
}

func (a *API) ListMedicals(c *gin.Context) {
	if a.requireUnrestricted(c) {
		items, err := a.Store.ListMedicals(c.Request.Context())
		answerItems(c, items, err)
	}
}

func (a *API) RecordMedical(c *gin.Context) {
	var body store.MedicalInput
	if !a.requireUnrestricted(c) || !bind(c, &body) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		answer(c, nil, a.Store.RecordMedical(c.Request.Context(), body, me))
	}
}

func (a *API) ListItems(c *gin.Context) {
	items, err := a.Store.ListItems(c.Request.Context(), "")
	answerItems(c, items, err)
}

func (a *API) SaveItem(c *gin.Context) {
	var id *uuid.UUID
	if c.Param("id") != "" {
		parsed, ok := parseID(c, "id")
		if !ok {
			return
		}
		id = &parsed
	}
	var body store.ItemInput
	if bind(c, &body) {
		item, err := a.Store.SaveItem(c.Request.Context(), id, body)
		answer(c, item, err)
	}
}

func (a *API) IssueItem(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		EmployeeNo string `json:"employee_no"`
	}
	if !ok || !bind(c, &body) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		answer(c, nil, a.Store.IssueItem(c.Request.Context(), id, body.EmployeeNo, me))
	}
}

// ReturnItem records an item handed back. One issued from inventory goes back
// to the store's bin it came from first; one reported lost stays out with the
// store, which writes it off.
func (a *API) ReturnItem(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		Condition string `json:"condition"`
	}
	if !ok || !bind(c, &body) {
		return
	}
	ctx := c.Request.Context()
	facts, err := a.Store.StaffItemFacts(ctx, id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if facts.Source == "inventory" && facts.Held && body.Condition != "lost" {
		if err := a.Warehouse.Return(ctx, facts.Tag, "hr-return-"+id.String()+"-"+c.GetHeader("Idempotency-Key")); err != nil {
			a.warehouseError(c, "return "+facts.Tag, err)
			return
		}
	}
	answer(c, nil, a.Store.ReturnItem(ctx, id, body.Condition))
}

func (a *API) ItemHistory(c *gin.Context) {
	if id, ok := parseID(c, "id"); ok {
		items, err := a.Store.ItemHistory(c.Request.Context(), id)
		answerItems(c, items, err)
	}
}

// ---------------------------------------------------------------------------
// Hiring and training
// ---------------------------------------------------------------------------

// ApplicationDetail leaves the pay offered out for those who only read along.
func (a *API) ApplicationDetail(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	item, err := a.Store.ApplicationDetail(c.Request.Context(), id,
		appmw.AllowsPermission(c, "erp.change_recruitment") || appmw.AllowsPermission(c, permPay))
	answer(c, item, err)
}

func (a *API) ScheduleInterview(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body store.InterviewInput
	if ok && bind(c, &body) {
		answer(c, nil, a.Store.ScheduleInterview(c.Request.Context(), id, body))
	}
}

func (a *API) ScoreInterview(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		Outcome string  `json:"outcome"`
		Score   float64 `json:"score"`
		Notes   string  `json:"notes"`
	}
	if ok && bind(c, &body) {
		answer(c, nil, a.Store.ScoreInterview(c.Request.Context(), id, body.Outcome, body.Score, body.Notes))
	}
}

func (a *API) SaveOffer(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body store.OfferInput
	if ok && bind(c, &body) {
		answer(c, nil, a.Store.SaveOffer(c.Request.Context(), id, body))
	}
}

func (a *API) RestoreApplication(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	item, err := a.Store.RestoreApplication(c.Request.Context(), id, a.resolveCallerEmployeeNo(c))
	answer(c, item, err)
}

func (a *API) AssignTraining(c *gin.Context) {
	var body struct {
		CourseCode  string   `json:"course_code"`
		EmployeeNos []string `json:"employee_nos"`
		Date        string   `json:"date"`
	}
	if !bind(c, &body) {
		return
	}
	sc, ok := a.requireScope(c)
	if !ok {
		return
	}
	for _, no := range body.EmployeeNos {
		if !sc.Allows(no) {
			writeStoreError(c, store.ErrForbidden)
			return
		}
	}
	booked, err := a.Store.AssignTraining(c.Request.Context(), body.CourseCode, body.EmployeeNos, body.Date)
	answer(c, gin.H{"booked": booked}, err)
}

// ---------------------------------------------------------------------------
// Saved reports
// ---------------------------------------------------------------------------

func (a *API) ListSavedReports(c *gin.Context) {
	a.mine(c, func(no string) (any, error) { return a.Store.ListSavedReports(c.Request.Context(), no) })
}

func (a *API) SaveReport(c *gin.Context) {
	var id *uuid.UUID
	if c.Param("id") != "" {
		parsed, ok := parseID(c, "id")
		if !ok {
			return
		}
		id = &parsed
	}
	var body struct {
		Name       string          `json:"name"`
		Definition json.RawMessage `json:"definition"`
	}
	if !bind(c, &body) {
		return
	}
	a.mine(c, func(no string) (any, error) {
		saved, err := a.Store.SaveReport(c.Request.Context(), id, body.Name, body.Definition, no)
		return gin.H{"id": saved}, err
	})
}

func (a *API) DeleteSavedReport(c *gin.Context)    { a.deleteReportRow(c, false) }
func (a *API) DeleteReportSchedule(c *gin.Context) { a.deleteReportRow(c, true) }

func (a *API) deleteReportRow(c *gin.Context, schedule bool) {
	if id, ok := parseID(c, "id"); ok {
		a.mine(c, func(no string) (any, error) {
			return nil, a.Store.DeleteReportRow(c.Request.Context(), schedule, id, no)
		})
	}
}

func (a *API) ScheduleReport(c *gin.Context) {
	var body store.ScheduleInput
	if bind(c, &body) {
		a.mine(c, func(no string) (any, error) { return nil, a.Store.ScheduleReport(c.Request.Context(), body, no) })
	}
}

// ---------------------------------------------------------------------------
// My own record
// ---------------------------------------------------------------------------

// mine runs something for the caller's own staff record.
func (a *API) mine(c *gin.Context, do func(employeeNo string) (any, error)) {
	no, ok := a.requireSigner(c)
	if !ok {
		return
	}
	item, err := do(no)
	answer(c, item, err)
}

// MyDesk is what the My HR page and the bell show about the caller. An
// unlinked sign-in gets an empty one, since the bell is on every page.
func (a *API) MyDesk(c *gin.Context) {
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	out := gin.H{"linked": no != ""}
	if no != "" {
		ctx := c.Request.Context()
		for key, load := range map[string]func() (any, error){
			"notices":           func() (any, error) { return a.Store.ListNotices(ctx, no) },
			"shifts":            func() (any, error) { return a.Store.MyShifts(ctx, no) },
			"training":          func() (any, error) { return a.Store.MyTraining(ctx, no) },
			"items":             func() (any, error) { return a.Store.ListItems(ctx, no) },
			"gear":              func() (any, error) { return a.Store.ListStockIssues(ctx, no) },
			"cases":             func() (any, error) { return a.Store.MyCases(ctx, no) },
			"grievances":        func() (any, error) { return a.Store.MyGrievances(ctx, no) },
			"incidents":         func() (any, error) { return a.Store.ListIncidents(ctx, no) },
			"suspensions":       func() (any, error) { return a.Store.MySuspension(ctx, no) },
			"details":           func() (any, error) { return a.Store.MyDetails(ctx, no) },
			"next_pay_day":      func() (any, error) { return a.Store.NextPayDay(ctx) },
			"documents_missing": func() (any, error) { return a.Store.MyDocumentsMissing(ctx, no) },
		} {
			if only := c.Query("only"); only != "" && only != key {
				continue
			}
			if out[key], err = load(); err != nil {
				writeStoreError(c, err)
				return
			}
		}
	}
	c.JSON(http.StatusOK, out)
}

func (a *API) ReadMyNotices(c *gin.Context) {
	a.mine(c, func(no string) (any, error) { return nil, a.Store.ReadNotices(c.Request.Context(), no) })
}

func (a *API) UpdateMyDetails(c *gin.Context) {
	var body map[string]string
	if bind(c, &body) {
		a.mine(c, func(no string) (any, error) { return a.Store.UpdateMyDetails(c.Request.Context(), no, body) })
	}
}

func (a *API) ReplyToMyCase(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		Text string `json:"text"`
	}
	if ok && bind(c, &body) {
		a.mine(c, func(no string) (any, error) {
			return nil, a.Store.ReplyToCase(c.Request.Context(), id, body.Text, no, true)
		})
	}
}

func (a *API) RaiseGrievance(c *gin.Context) {
	var body struct {
		Category string `json:"category"`
		Title    string `json:"title"`
		Text     string `json:"text"`
	}
	if bind(c, &body) {
		a.mine(c, func(no string) (any, error) {
			return nil, a.Store.RaiseGrievance(c.Request.Context(), no, body.Category, body.Title, body.Text)
		})
	}
}

func (a *API) ReportIncident(c *gin.Context) {
	var body store.IncidentInput
	if bind(c, &body) {
		a.mine(c, func(no string) (any, error) { return a.Store.ReportIncident(c.Request.Context(), body, no) })
	}
}

// RecordGrievance: HR writes down a grievance raised in person or on paper.
func (a *API) RecordGrievance(c *gin.Context) {
	var body struct {
		EmployeeNo string `json:"employee_no"`
		Category   string `json:"category"`
		Title      string `json:"title"`
		Text       string `json:"text"`
	}
	d, ok := a.signedDesk(c)
	if !ok || !bind(c, &body) {
		return
	}
	ref, err := a.Store.RecordGrievance(c.Request.Context(), body.EmployeeNo, body.Category, body.Title, body.Text, d.EmployeeNo)
	answer(c, gin.H{"reference": ref}, err)
}

// HRChanges is the desks' trail in words; case lines only for those who see cases.
func (a *API) HRChanges(c *gin.Context) {
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, err := a.Store.HRChanges(c.Request.Context(), appmw.AllowsPermission(c, "erp.view_disciplinary"), limit)
	answerItems(c, items, err)
}
