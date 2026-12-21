package handlers

import (
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
)

// CorrectAttendance changes a day's times and keeps what it replaced.
func (a *API) CorrectAttendance(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body store.AttendanceCorrection
	if !ok || !bind(c, &body) {
		return
	}
	a.onAttendance(c, id, func(me string) (any, error) {
		return a.Store.CorrectAttendance(c.Request.Context(), id, body, me)
	})
}

// UndoAttendanceCorrection puts back the times a correction replaced.
func (a *API) UndoAttendanceCorrection(c *gin.Context) {
	if id, ok := parseID(c, "id"); ok {
		a.onAttendance(c, id, func(me string) (any, error) {
			return a.Store.UndoAttendanceCorrection(c.Request.Context(), id, me)
		})
	}
}

// onAttendance runs do for a signed-in caller whose scope covers the day's owner.
func (a *API) onAttendance(c *gin.Context, id uuid.UUID, do func(me string) (any, error)) {
	owner, err := a.Store.AttendanceOwner(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if !a.requireEmployeeInScope(c, owner) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		item, err := do(me)
		answer(c, item, err)
	}
}

// ReopenLeaveRequest puts a decided request back to waiting (HR).
func (a *API) ReopenLeaveRequest(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		Note string `json:"note"`
	}
	if !ok || !bind(c, &body) || !a.requireUnrestricted(c) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		item, err := a.Store.ReopenLeaveRequest(c.Request.Context(), id, body.Note, me)
		answer(c, item, err)
	}
}

// AttendanceNote asks somebody to explain a day, on their bell.
func (a *API) AttendanceNote(c *gin.Context) {
	no := c.Param("employee_no")
	var body struct {
		Date   string `json:"date"`
		Kind   string `json:"kind"`
		Detail string `json:"detail"`
	}
	if !bind(c, &body) || !a.requireEmployeeInScope(c, no) {
		return
	}
	if _, ok := a.requireSigner(c); ok {
		item, err := a.Store.AttendanceNote(c.Request.Context(), no, body.Date, body.Kind, body.Detail)
		answer(c, item, err)
	}
}

// ApproveWaitingCasualDays approves every waiting day the caller did not record.
func (a *API) ApproveWaitingCasualDays(c *gin.Context) {
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	if sc, ok := a.casualScope(c); ok {
		item, err := a.Store.ApproveWaitingCasualDays(c.Request.Context(), me, sc)
		answer(c, item, err)
	}
}

// CalibrateReview sets the agreed rating at calibration (HR).
func (a *API) CalibrateReview(c *gin.Context) {
	id, ok := parseID(c, "id")
	var body struct {
		OverallRating float64 `json:"overall_rating"`
		Reason        string  `json:"reason"`
	}
	if !ok || !bind(c, &body) || !a.requireUnrestricted(c) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		item, err := a.Store.CalibrateReview(c.Request.Context(), id, body.OverallRating, body.Reason, me)
		answer(c, item, err)
	}
}

// ResetReview starts a review again from draft (HR).
func (a *API) ResetReview(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok || !a.requireUnrestricted(c) {
		return
	}
	if me, ok := a.requireSigner(c); ok {
		item, err := a.Store.ResetReview(c.Request.Context(), id, me)
		answer(c, item, err)
	}
}
