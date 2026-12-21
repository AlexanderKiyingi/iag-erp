package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/store"
)

// RecordDevicePunches takes a batch of punches from iag-access-devices.
//
// No scope check: the caller is a service, not a person, and the permission is
// granted to that service's client alone. A resent punch is counted as a
// duplicate, and a punch for an unknown employee comes back in "rejected" so
// the sender can stop resending it. Both are a 200: the batch was handled.
func (a *API) RecordDevicePunches(c *gin.Context) {
	var body struct {
		Punches []store.DevicePunchInput `json:"punches"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(body.Punches) > store.MaxDevicePunchBatch {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "too many punches in one request", "max": store.MaxDevicePunchBatch})
		return
	}
	res, err := a.Store.RecordDevicePunches(c.Request.Context(), body.Punches)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

// ListAttendancePunches returns the punches behind one person's day:
// GET /v1/attendance/punches?employee_no=…&date=YYYY-MM-DD.
func (a *API) ListAttendancePunches(c *gin.Context) {
	employeeNo := c.Query("employee_no")
	if !a.requireEmployeeInScope(c, employeeNo) {
		return
	}
	items, err := a.Store.ListAttendancePunches(c.Request.Context(), employeeNo, c.Query("date"))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}
