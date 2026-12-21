package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
)

// Leave policies and carry-over (migration 033).

func (a *API) ListLeavePolicies(c *gin.Context) {
	items, err := a.Store.ListLeavePolicies(c.Request.Context())
	answerItems(c, items, err)
}

func (a *API) CreateLeavePolicy(c *gin.Context) {
	var body store.LeavePolicyInput
	if !bind(c, &body) {
		return
	}
	item, err := a.Store.SaveLeavePolicy(c.Request.Context(), nil, body)
	answer(c, item, err)
}

func (a *API) UpdateLeavePolicy(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeStoreError(c, store.ErrNotFound)
		return
	}
	var body store.LeavePolicyInput
	if !bind(c, &body) {
		return
	}
	item, err := a.Store.SaveLeavePolicy(c.Request.Context(), &id, body)
	answer(c, item, err)
}

// DeactivateLeavePolicy is the delete button: the policy stops applying and
// its record stays.
func (a *API) DeactivateLeavePolicy(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeStoreError(c, store.ErrNotFound)
		return
	}
	if err := a.Store.DeactivateLeavePolicy(c.Request.Context(), id); err != nil {
		writeStoreError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// ListLeaveCarry is annual leave carried into a year, by person, within the
// caller's access scope.
func (a *API) ListLeaveCarry(c *gin.Context) {
	sc, ok := a.requireScope(c)
	if !ok {
		return
	}
	year, _ := strconv.Atoi(c.Query("year"))
	items, err := a.Store.ListLeaveCarry(c.Request.Context(), year, sc.Filter())
	answerItems(c, items, err)
}

// SetLeaveCarry records HR's own figure for one person's carried days, with
// the reason; days null clears it so the policy decides again.
func (a *API) SetLeaveCarry(c *gin.Context) {
	employeeNo := c.Param("employee_no")
	if !a.requireEmployeeInScope(c, employeeNo) {
		return
	}
	var body struct {
		Year   int      `json:"year"`
		Days   *float64 `json:"days"`
		Reason string   `json:"reason"`
	}
	if !bind(c, &body) {
		return
	}
	var (
		item store.LeaveCarry
		err  error
	)
	if body.Days == nil {
		item, err = a.Store.ClearLeaveCarry(c.Request.Context(), employeeNo, body.Year)
	} else {
		item, err = a.Store.SetLeaveCarry(c.Request.Context(), employeeNo, body.Year, *body.Days, body.Reason,
			a.resolveCallerEmployeeNo(c))
	}
	answer(c, item, err)
}
