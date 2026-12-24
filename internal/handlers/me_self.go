package handlers

import (
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
)

// The caller's own HR, for every member of staff.
//
// The HR routes are guarded by HR permissions (erp.view_leave, erp.change_leave,
// erp.change_attendance, erp.view_payslip …) and the gateway refuses a caller
// who holds none of them before this service is asked. Ordinary staff hold
// none, so a person could not see their own leave, clock in, or open their own
// payslips. These routes need only a sign-in linked to a staff record: the
// employee number is never taken from the request, it is the caller's own, so
// there is nothing here a permission would add. HR keeps using the full routes.
//
// Every route answers 403 employee_link_required for a sign-in that is not
// linked to anybody, the same answer the staff-request desk gives.

// meEmployeeNo is the caller's employee number, or a written refusal.
func (a *API) meEmployeeNo(c *gin.Context) (string, bool) {
	return a.requireSigner(c)
}

// MyEmployee answers who the caller is to HR: their own staff record.
func (a *API) MyEmployee(c *gin.Context) {
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	item, err := a.Store.GetEmployee(c.Request.Context(), no)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	one := []store.Employee{*item}
	if err := a.Store.WithAnnualCarry(c.Request.Context(), one); err != nil {
		log.Printf("leave carry for employee %s: %v", item.EmployeeNo, err)
	}
	c.JSON(http.StatusOK, one[0])
}

// MyLeaveRequests lists the caller's own leave requests, newest first.
func (a *API) MyLeaveRequests(c *gin.Context) {
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	items, err := a.Store.ListLeaveRequests(c.Request.Context(), store.ListLeaveRequestsFilter{
		Status:                c.Query("status"),
		Limit:                 queryInt(c, "limit", 200),
		Offset:                queryInt(c, "offset", 0),
		RestrictToEmployeeNos: []string{no},
	})
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// CreateMyLeaveRequest files leave for the caller. An employee_no in the body is
// ignored: filing for somebody else is a manager's job on the HR route.
func (a *API) CreateMyLeaveRequest(c *gin.Context) {
	var body store.CreateLeaveRequestInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	body.EmployeeNo = no
	item, err := a.Store.CreateLeaveRequest(c.Request.Context(), body)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusCreated, item)
}

// CancelMyLeaveRequest withdraws one of the caller's own requests while it is
// still pending. Somebody else's request reads as not found, so the route does
// not confirm that an id exists.
func (a *API) CancelMyLeaveRequest(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	existing, err := a.Store.GetLeaveRequest(ctx, id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if existing.EmployeeNo != no {
		writeStoreError(c, store.ErrNotFound)
		return
	}
	item, err := a.Store.CancelLeaveRequest(ctx, id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

// MyLeaveBalance is the caller's balance for one leave type (annual by default).
func (a *API) MyLeaveBalance(c *gin.Context) {
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	item, err := a.Store.GetLeaveBalance(c.Request.Context(), no, c.DefaultQuery("type", "ANNUAL"), queryInt(c, "year", 0))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

// MyLeaveTypes lists the leave a person can ask for. The list is company
// policy, not anybody's record, but it sits behind erp.view_leave on the HR
// route, so the leave form had nothing to offer staff.
func (a *API) MyLeaveTypes(c *gin.Context) {
	if _, ok := a.meEmployeeNo(c); !ok {
		return
	}
	a.ListLeaveTypes(c)
}

// MyAttendance lists the caller's own days, optionally one date.
func (a *API) MyAttendance(c *gin.Context) {
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	items, err := a.Store.ListAttendanceScoped(c.Request.Context(), c.Query("date"), "", "",
		queryInt(c, "limit", 50), queryInt(c, "offset", 0), []string{no})
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// MyClock records the caller's own arrival or departure at the server's clock.
func (a *API) MyClock(out bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		no, ok := a.meEmployeeNo(c)
		if !ok {
			return
		}
		ctx := c.Request.Context()
		if !out {
			suspended, err := a.Store.IsSuspended(ctx, no)
			if err != nil {
				writeStoreError(c, err)
				return
			}
			if suspended {
				c.JSON(http.StatusConflict, gin.H{"error": "this person is suspended and cannot clock in", "code": "suspended"})
				return
			}
		}
		var (
			item *store.AttendanceRecord
			err  error
		)
		if out {
			item, err = a.Store.ClockOut(ctx, no)
		} else {
			item, err = a.Store.ClockIn(ctx, no)
		}
		if err != nil {
			writeStoreError(c, err)
			return
		}
		c.JSON(http.StatusOK, item)
	}
}

// MyPayslips lists the caller's own payslips, newest first.
func (a *API) MyPayslips(c *gin.Context) {
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	items, err := a.Store.ListEmployeePayslips(c.Request.Context(), no, queryInt(c, "limit", 24))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// SignMyReview is POST /performance/reviews/:id/sign under /me, which the
// gateway lets every signed-in person reach. signReview decides who may sign
// as which party, exactly as on the HR route.
func (a *API) SignMyReview(c *gin.Context) {
	a.SignReview(c)
}
