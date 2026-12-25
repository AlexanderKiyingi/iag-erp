package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/settings"
	"github.com/gin-gonic/gin"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/switches"
)

// The HR service switches, changed from the HR app's Settings.

// switchOn is a Bool switch in force: the saved value, else what the service
// read at start-up (tests build an API without switches).
func (a *API) switchOn(key string, fallback bool) bool {
	if a.Switches == nil {
		return fallback
	}
	return a.Switches.Bool(key)
}

func (a *API) switchValue(key, fallback string) string {
	if a.Switches == nil {
		return fallback
	}
	return a.Switches.Value(key)
}

func (a *API) payrollOn() bool {
	fallback := false
	if a.Cfg != nil {
		fallback = a.Cfg.PayrollEnabled
	}
	return a.switchOn(switches.KeyPayroll, fallback)
}

// requirePayroll closes the payroll routes while payroll is switched off. They
// answer as if they were not there, as they did when the switch was read only
// at start-up, so the HR app hides its payroll screens the same way.
func (a *API) requirePayroll(atStart bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		on := atStart
		if a.Switches != nil {
			on = a.Switches.Bool(switches.KeyPayroll)
		}
		if !on {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "payroll is switched off", "code": "payroll_off"})
			return
		}
		c.Next()
	}
}

func switchActor(c *gin.Context) switches.Actor {
	a := switches.Actor{
		HR:       appmw.AllowsPermission(c, permHRDesk),
		Finance:  appmw.AllowsPermission(c, permFinance),
		Director: appmw.AllowsPermission(c, permDirector),
	}
	if claims, ok := appmw.PlatformClaims(c); ok {
		a.ID = strings.TrimSpace(claims.Subject)
		a.Name = strings.TrimSpace(claims.Name)
		if a.Name == "" {
			a.Name = strings.TrimSpace(claims.Email)
		}
	}
	return a
}

type switchRow struct {
	settings.Value
	Editable    bool             `json:"editable"`
	Revision    string           `json:"revision,omitempty"`
	SavedBy     string           `json:"saved_by,omitempty"`
	SavedAt     *time.Time       `json:"saved_at,omitempty"`
	SavedReason string           `json:"saved_reason,omitempty"`
	RailwayText string           `json:"railway_value,omitempty"`
	ConfirmDesk string           `json:"confirm_desk,omitempty"`
	Pending     *switches.Change `json:"pending,omitempty"`
	CanChange   bool             `json:"can_change"`
	CanConfirm  bool             `json:"can_confirm"`
	Blockers    []string         `json:"blockers,omitempty"`
	Unused      bool             `json:"unused,omitempty"`
}

// unusedSettings are declared but read by nothing any more: celebrations have
// their own settings page now. Shown, never editable.
var unusedSettings = map[string]bool{"HR_BIRTHDAY_NOTIFY_EMAILS": true, "APP_NAME": true}

// switchReport is every declared setting with what the app needs to show and
// change it.
func (a *API) switchReport(ctx context.Context, actor switches.Actor) (gin.H, error) {
	report := a.SettingsReport()
	pending := []switches.Change{}
	if a.Switches != nil {
		var err error
		if pending, err = a.Switches.Pending(ctx, actor.ID); err != nil {
			return nil, err
		}
	}
	waiting := map[string]*switches.Change{}
	for i := range pending {
		waiting[pending[i].Key] = &pending[i]
	}
	var blockers []string
	if a.Switches != nil && a.Store != nil {
		blockers, _ = a.Store.PayrollBlockers(ctx)
	}
	rows := make([]switchRow, 0, len(report.Settings))
	for _, v := range report.Settings {
		row := switchRow{Value: v, Unused: unusedSettings[v.Key]}
		if d, ok := switches.Find(v.Key); ok && a.Switches != nil {
			row.Editable = true
			row.CanChange = actor.HR
			row.ConfirmDesk = string(d.Desk)
			row.Revision = a.Switches.Revision(v.Key)
			row.RailwayText = a.Switches.Base(v.Key)
			source, saved := a.Switches.Source(v.Key)
			row.Source = source
			if saved != nil {
				row.Value.Value = reportedValue(d, saved.Value)
				row.IsSet = true
				row.SavedBy, row.SavedReason = saved.SavedByName, saved.Reason
				at := saved.SavedAt
				row.SavedAt = &at
			}
			if p := waiting[v.Key]; p != nil {
				row.Pending = p
				row.CanConfirm = !p.ProposedByMe && ((p.ConfirmDesk == string(switches.Finance) && actor.Finance) ||
					(p.ConfirmDesk == string(switches.Director) && actor.Director))
			}
			if v.Key == switches.KeyPayroll {
				row.Blockers = blockers
			}
		}
		rows = append(rows, row)
	}
	return gin.H{"service": report.Service, "settings": rows, "pending": pending}, nil
}

func reportedValue(d switches.Def, v string) any {
	switch d.Kind {
	case switches.Bool:
		return v == "true"
	}
	return v
}

// SettingsReport is the declared settings with the values in force, saved
// values included.
func (a *API) SettingsReport() settings.Report {
	report := SettingsRegistry(a.Cfg).Report()
	if a.Switches == nil {
		return report
	}
	for i, v := range report.Settings {
		d, ok := switches.Find(v.Key)
		if !ok {
			continue
		}
		if source, saved := a.Switches.Source(v.Key); saved != nil {
			report.Settings[i].Value = reportedValue(d, saved.Value)
			report.Settings[i].Source = source
			report.Settings[i].IsSet = true
		}
	}
	return report
}

// AdminSettings is GET /admin/settings for IAG Admin, with values saved in the
// HR app shown as such.
func (a *API) AdminSettings(c *gin.Context) { c.JSON(http.StatusOK, a.SettingsReport()) }

// ListSwitches is GET /hr-settings/switches.
func (a *API) ListSwitches(c *gin.Context) {
	out, err := a.switchReport(c.Request.Context(), switchActor(c))
	if err != nil {
		writeSwitchError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// SetSwitch is PUT /hr-settings/switches/:key {value, reason, revision}:
// 200 when it applied, 202 when it waits for the confirming desk.
func (a *API) SetSwitch(c *gin.Context) {
	if !a.switchesReady(c) {
		return
	}
	var body struct {
		Value    *string `json:"value"`
		Reason   string  `json:"reason"`
		Revision string  `json:"revision"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Value == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "send {value, reason, revision}"})
		return
	}
	out, err := a.Switches.Set(c.Request.Context(), switchActor(c), c.Param("key"), *body.Value, body.Reason, body.Revision)
	a.answerSwitch(c, out, err)
}

// ResetSwitch is POST /hr-settings/switches/:key/reset {reason, revision}: the
// Railway value applies again.
func (a *API) ResetSwitch(c *gin.Context) {
	if !a.switchesReady(c) {
		return
	}
	var body struct {
		Reason   string `json:"reason"`
		Revision string `json:"revision"`
	}
	_ = c.ShouldBindJSON(&body)
	out, err := a.Switches.Reset(c.Request.Context(), switchActor(c), c.Param("key"), body.Reason, body.Revision)
	a.answerSwitch(c, out, err)
}

func (a *API) answerSwitch(c *gin.Context, out switches.Outcome, err error) {
	if err != nil {
		writeSwitchError(c, err)
		return
	}
	status := http.StatusOK
	if !out.Applied {
		status = http.StatusAccepted
	}
	c.JSON(status, gin.H{"ok": true, "applied": out.Applied, "change": out.Change, "value": a.Switches.Value(out.Change.Key)})
}

// SwitchHistory is GET /hr-settings/switches/:key/history.
func (a *API) SwitchHistory(c *gin.Context) {
	if !a.switchesReady(c) {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, err := a.Switches.History(c.Request.Context(), switchActor(c).ID, c.Param("key"), limit)
	if err != nil {
		writeSwitchError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// ActOnSwitchChange is POST /hr-settings/switch-changes/:id/decide
// {approve, note} or /withdraw.
func (a *API) ActOnSwitchChange(c *gin.Context) {
	if !a.switchesReady(c) {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	actor := switchActor(c)
	switch c.Param("action") {
	case "decide":
		var body struct {
			Approve *bool  `json:"approve"`
			Note    string `json:"note"`
		}
		if err := c.ShouldBindJSON(&body); err != nil || body.Approve == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "send {approve, note}"})
			return
		}
		ch, err := a.Switches.Decide(c.Request.Context(), actor, id, *body.Approve, body.Note)
		if err != nil {
			writeSwitchError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "change": ch, "value": a.Switches.Value(ch.Key)})
	case "withdraw":
		ch, err := a.Switches.Withdraw(c.Request.Context(), actor, id)
		if err != nil {
			writeSwitchError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "change": ch})
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	}
}

func (a *API) switchesReady(c *gin.Context) bool {
	if a.Switches == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "switches are not available on this deployment", "code": "switches_unavailable"})
		return false
	}
	return true
}

func writeSwitchError(c *gin.Context, err error) {
	var r *switches.Refusal
	switch {
	case errors.As(err, &r):
		c.JSON(http.StatusConflict, gin.H{"error": r.Reason, "code": "refused"})
	case errors.Is(err, switches.ErrUnknown):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error(), "code": "not_editable"})
	case errors.Is(err, switches.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	case errors.Is(err, switches.ErrRevision):
		c.JSON(http.StatusConflict, gin.H{"error": "somebody changed this switch since you opened it; reload to see their change", "code": "REVISION_CONFLICT"})
	case errors.Is(err, switches.ErrForbidden):
		c.JSON(http.StatusForbidden, gin.H{"error": "you can't make this change", "code": "forbidden"})
	default:
		writeStoreError(c, err)
	}
}
