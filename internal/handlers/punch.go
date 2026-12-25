package handlers

/*
Clock-in and clock-out, with the location checked here.

Every punch that reaches this service is checked against the sites, blocks
and route corridors HR set up (store.CheckPunchLocation, the same rule the HR
app uses) and written to the punch-attempt log, kept or refused.

CLOCK_GEOFENCE_ENFORCED decides what a punch from outside the fences gets:

  - off (the default): it is kept and its verdict recorded, so HR's
    exceptions report shows it. Nobody is refused by this service.
  - on: it is refused with 403 outside_geofence, unless a person who may
    change attendance gives an override reason. A member of staff cannot
    override their own punch.

Off by default because a person whose site has no fence would be refused
every punch: check the sites first, then switch it on.
*/

import (
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
	"iag-erp/backend/internal/switches"
)

type punchBody struct {
	EmployeeNo     string   `json:"employee_no"`
	Latitude       *float64 `json:"latitude"`
	Longitude      *float64 `json:"longitude"`
	AccuracyM      *float64 `json:"accuracy_m"`
	WifiBSSID      string   `json:"wifi_bssid"`
	OverrideReason string   `json:"override_reason"`
	TerminalID     string   `json:"terminal_id"`
	Notes          string   `json:"notes"`
}

// callerLabel is how the trail and the punch log name the caller.
func callerLabel(c *gin.Context) (name, email string) {
	claims, ok := appmw.PlatformClaims(c)
	if !ok {
		return "", ""
	}
	name = strings.TrimSpace(claims.Name)
	email = strings.TrimSpace(claims.Email)
	if name == "" {
		name = email
	}
	if name == "" && claims.IsService() {
		name = "service " + claims.ClientID
	}
	return name, email
}

func (b punchBody) hasFix() bool {
	return b.Latitude != nil && b.Longitude != nil &&
		*b.Latitude >= -90 && *b.Latitude <= 90 && *b.Longitude >= -180 && *b.Longitude <= 180
}

// checkPunch gives the service's verdict on where the punch was made.
func (a *API) checkPunch(c *gin.Context, no string, b punchBody) (store.GeofenceCheck, error) {
	if !b.hasFix() {
		return store.GeofenceCheck{Status: "Unchecked", Note: "No location was sent with this punch."}, nil
	}
	ctx := c.Request.Context()
	zones, corridors, err := a.Store.PunchFences(ctx)
	if err != nil {
		return store.GeofenceCheck{}, err
	}
	site, route, err := a.Store.PunchPlace(ctx, no)
	if err != nil {
		return store.GeofenceCheck{}, err
	}
	accuracy := 0.0
	if b.AccuracyM != nil && *b.AccuracyM > 0 {
		accuracy = *b.AccuracyM
	}
	return store.CheckPunchLocation(store.GeoPoint{Lat: *b.Latitude, Lng: *b.Longitude},
		accuracy, zones, corridors, site, route), nil
}

func (a *API) geofenceEnforced() bool {
	return a.Cfg != nil && a.switchOn(switches.KeyGeofence, a.Cfg.ClockGeofenceEnforced)
}

func punchKind(out bool) string {
	if out {
		return "out"
	}
	return "in"
}

// recordAttempt writes one row of the punch log. A failure to write it is
// logged and does not change the answer the punch gets.
func (a *API) recordAttempt(c *gin.Context, p store.PunchAttempt) {
	if _, err := a.Store.RecordPunchAttempt(c.Request.Context(), p); err != nil {
		log.Printf("punch attempt for %s not recorded: %v", p.EmployeeNo, err)
	}
}

func attemptFrom(no string, out bool, b punchBody, check store.GeofenceCheck, by string) store.PunchAttempt {
	return store.PunchAttempt{
		EmployeeNo:   no,
		Kind:         punchKind(out),
		Verification: check.Status,
		Reason:       check.Note,
		ZoneName:     check.Zone,
		ZoneKind:     check.ZoneKind,
		DistanceM:    check.DistanceM,
		Latitude:     b.Latitude,
		Longitude:    b.Longitude,
		AccuracyM:    b.AccuracyM,
		WifiBSSID:    b.WifiBSSID,
		TerminalID:   b.TerminalID,
		RecordedBy:   by,
	}
}

/*
punch clocks one person in or out.

mayOverride is whether the caller may give an override reason: true on HR's
route (it needs erp.change_attendance), false on a member of staff's own.
*/
func (a *API) punch(c *gin.Context, no string, out bool, b punchBody, mayOverride bool) {
	ctx := c.Request.Context()
	by, _ := callerLabel(c)
	if !out {
		suspended, err := a.Store.IsSuspended(ctx, no)
		if err != nil {
			writeStoreError(c, err)
			return
		}
		if suspended {
			p := attemptFrom(no, out, b, store.GeofenceCheck{Status: "Unchecked"}, by)
			p.Reason = "This person is suspended and cannot clock in."
			a.recordAttempt(c, p)
			c.JSON(http.StatusConflict, gin.H{"error": "this person is suspended and cannot clock in", "code": "suspended"})
			return
		}
	}

	check, err := a.checkPunch(c, no, b)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	attempt := attemptFrom(no, out, b, check, by)
	override := strings.TrimSpace(b.OverrideReason)
	if override != "" && !mayOverride {
		c.JSON(http.StatusForbidden, gin.H{
			"error": "you cannot override your own punch; ask a supervisor",
			"code":  "override_not_allowed",
		})
		return
	}

	if !check.Allowed() && a.geofenceEnforced() {
		if override == "" {
			attempt.Accepted = false
			a.recordAttempt(c, attempt)
			c.JSON(http.StatusForbidden, gin.H{
				"error":        check.Note,
				"code":         "outside_geofence",
				"verification": check.Status,
				"zone":         check.Zone,
				"distance_m":   check.DistanceM,
			})
			return
		}
		attempt.OverrideReason = override
		attempt.OverriddenBy = by
	} else if override != "" {
		attempt.OverrideReason = override
		attempt.OverriddenBy = by
	}

	note := check.Note
	if attempt.OverrideReason != "" {
		note = "Override by " + attempt.OverriddenBy + ": " + attempt.OverrideReason + " · " + note
	}
	ev := store.PunchEvidence{
		Latitude: b.Latitude, Longitude: b.Longitude, AccuracyM: b.AccuracyM,
		WifiBSSID: b.WifiBSSID, VerificationNote: note,
	}
	switch check.ZoneKind {
	case "site":
		ev.Location = check.Zone
	case "block":
		ev.Block = check.Zone
	}
	var item *store.AttendanceRecord
	if out {
		item, err = a.Store.ClockOut(ctx, no, ev)
	} else {
		item, err = a.Store.ClockIn(ctx, no, ev)
	}
	if err != nil {
		writeStoreError(c, err)
		return
	}
	attempt.Accepted = true
	a.recordAttempt(c, attempt)
	c.JSON(http.StatusOK, gin.H{
		"attendance":   item,
		"verification": check.Status,
		"note":         check.Note,
		"zone":         check.Zone,
		"distance_m":   check.DistanceM,
		// The day's fields at the top level too, as the routes answered before.
		"id":          item.ID,
		"clock_in":    item.ClockIn,
		"clock_out":   item.ClockOut,
		"work_date":   item.WorkDate,
		"status":      item.Status,
		"employee_no": item.EmployeeNo,
	})
}

// MyPunchCheck answers where the caller's location stands, without punching:
// the app shows it before the person presses Clock in. Staff cannot read the
// fences themselves.
func (a *API) MyPunchCheck(c *gin.Context) {
	var b punchBody
	if err := bindJSONCoerced(c, &b); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	check, err := a.checkPunch(c, no, b)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"verification": check.Status,
		"allowed":      check.Allowed(),
		"enforced":     a.geofenceEnforced(),
		"note":         check.Note,
		"zone":         check.Zone,
		"zone_kind":    check.ZoneKind,
		"distance_m":   check.DistanceM,
	})
}

type refusedPunchBody struct {
	punchBody
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// recordRefused logs a punch the device refused before sending it (a failed
// or spoofed fingerprint). The location verdict is still this service's own.
func (a *API) recordRefused(c *gin.Context, no string, b refusedPunchBody) {
	kind := strings.ToLower(strings.TrimSpace(b.Kind))
	if kind != "in" && kind != "out" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind must be in or out"})
		return
	}
	check, err := a.checkPunch(c, no, b.punchBody)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	by, _ := callerLabel(c)
	p := attemptFrom(no, kind == "out", b.punchBody, check, by)
	p.Accepted = false
	p.DecidedBy = "device"
	if r := strings.TrimSpace(b.Reason); r != "" {
		if len(r) > 500 {
			r = r[:500]
		}
		p.Reason = r + " · " + check.Note
	}
	saved, err := a.Store.RecordPunchAttempt(c.Request.Context(), p)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusCreated, saved)
}

// RecordMyRefusedPunch logs the caller's own refused punch.
func (a *API) RecordMyRefusedPunch(c *gin.Context) {
	var b refusedPunchBody
	if err := bindJSONCoerced(c, &b); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	a.recordRefused(c, no, b)
}

// RecordRefusedPunch logs a refused punch a supervisor or kiosk made for
// somebody (erp.change_attendance).
func (a *API) RecordRefusedPunch(c *gin.Context) {
	var b refusedPunchBody
	if err := bindJSONCoerced(c, &b); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	no := strings.TrimSpace(b.EmployeeNo)
	if no == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "employee_no is required"})
		return
	}
	if !a.requireEmployeeInScope(c, no) {
		return
	}
	a.recordRefused(c, no, b)
}

// ListPunchAttempts is HR's read of the punch log (erp.view_attendance).
func (a *API) ListPunchAttempts(c *gin.Context) {
	sc, ok := a.requireScope(c)
	if !ok {
		return
	}
	items, err := a.Store.ListPunchAttempts(c.Request.Context(), store.ListPunchAttemptsFilter{
		EmployeeNo:            c.Query("employee_no"),
		RefusedOnly:           c.Query("refused") == "1" || c.Query("refused") == "true",
		From:                  c.Query("from"),
		To:                    c.Query("to"),
		Limit:                 queryInt(c, "limit", 200),
		Offset:                queryInt(c, "offset", 0),
		RestrictToEmployeeNos: sc.Filter(),
	})
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}
