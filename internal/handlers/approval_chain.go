/*
The chain endpoints: one hop along the approval desks.

Which permission a hop needs depends on where it is going -- an intermediate
review is erp.run_payroll, CEO sign-off is erp.approve_payroll, the Finance
release is erp.post_payroll -- and route middleware runs before anything has
read the body. So the routes carry the permissive guard and these handlers gate
the terminal hop themselves, through middleware.AllowsPermission, which is the
same rule RequirePermission applies.

Everything else is delegated. The store decides whether a hop is legal for the
chain's shape, and the existing verbs decide whether the resulting transition is
legal for the record: self-approval, the posted-period uniqueness index, the
manager's own reporting tree.
*/
package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// bindChainHop reads and normalises the body every chain endpoint takes.
func bindChainHop(c *gin.Context) (store.ChainInput, bool) {
	var in store.ChainInput
	if err := bindJSONCoerced(c, &in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return in, false
	}
	if in.Action == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "action must be advance, reject or amend"})
		return in, false
	}
	return in, true
}

/*
gateChainHop refuses a hop the caller does not hold the permission for.

The refusal names the codename it wanted, because the whole point of splitting
these is that a holder of one is deliberately not a holder of the next -- and a
403 that does not say which grant is missing sends somebody to the wrong
administrator.
*/
func (a *API) gateChainHop(c *gin.Context, subject store.ApprovalSubject, id uuid.UUID, in store.ChainInput) bool {
	code := store.ChainPermission(subject, in.Action, in.ToStage)
	if code != "" && !appmw.AllowsPermission(c, code) {
		c.JSON(http.StatusForbidden, gin.H{
			"error":               "permission denied: " + code,
			"required_permission": code,
		})
		return false
	}
	return a.gateStoredDesk(c, subject, id, in)
}

/*
gateStoredDesk applies what the stored chain adds to the code's own check, when
APPROVAL_CHAINS_FROM_DB is on: the permission the desk itself asks for, and the
groups (or role patterns) that may act at it. It only ever narrows -- the
permission the code requires above is checked first and cannot be loosened.

A desk that names no group (the seeded ones) adds nothing, so the answer is the
same as with the switch off.
*/
func (a *API) gateStoredDesk(c *gin.Context, subject store.ApprovalSubject, id uuid.UUID, in store.ChainInput) bool {
	if a.Store.ChainStore() == nil || strings.ToLower(strings.TrimSpace(in.Action)) != "advance" {
		return true
	}
	desk, ok, err := a.Store.ChainDeskFor(c.Request.Context(), subject, id, in.ToStage)
	if err != nil {
		writeStoreError(c, err)
		return false
	}
	if !ok {
		// Not a desk of this version: the store refuses it with the right error.
		return true
	}
	if p := strings.TrimSpace(desk.RequiredPerm); p != "" && !appmw.AllowsPermission(c, p) {
		c.JSON(http.StatusForbidden, gin.H{
			"error":               "permission denied: " + p,
			"required_permission": p,
		})
		return false
	}
	if !store.DeskRestrictsHolders(desk) {
		return true
	}
	claims, hasClaims := appmw.PlatformClaims(c)
	if !hasClaims || claims == nil {
		// No token: local or unwired deployment, as AllowsPermission treats it.
		return true
	}
	actor := approvalchain.Actor{
		ID:     claims.Email,
		Roles:  claims.Groups,
		Groups: claims.Groups,
		Admin:  claims.IsSuperuser || claims.IsStaff,
	}
	// The engine compiles role patterns when a chain is built, so build a
	// one-desk chain to ask the same question the engine would.
	reg, err := approvalchain.NewRegistry(approvalchain.Chain{
		Key: "desk", AllowAutoApprove: true,
		Desks: []approvalchain.Desk{{
			Key: approvalchain.DeskKey(desk.Key), Groups: desk.Groups, RolePatterns: desk.RolePatterns,
		}},
	})
	if err != nil {
		writeStoreError(c, err)
		return false
	}
	ch, _ := reg.Get("desk")
	if holder, found := ch.Desk(approvalchain.DeskKey(desk.Key)); found && holder.Holds(actor) {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{
		"error":  "this desk is held by " + strings.Join(desk.Groups, ", "),
		"code":   "not_desk_holder",
		"desk":   desk.Key,
		"groups": desk.Groups,
	})
	return false
}

// PayrollRunChain moves a run one desk along, or rejects it, or sends it back.
func (a *API) PayrollRunChain(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	in, ok := bindChainHop(c)
	if !ok {
		return
	}
	if !a.gateChainHop(c, store.SubjectPayrollRun, id, in) {
		return
	}
	// Who acted is recorded from the session, never from the body: a trail an
	// approver can sign with somebody else's name is not a trail. ApprovePayroll
	// also refuses the preparer's own approval on this value, so accepting a
	// caller-supplied one would hand them a way around it.
	actor, ok := a.callerEmployeeNo(c)
	if !ok {
		return
	}
	in.ActorEmployeeNo = actor

	run, err := a.Store.MovePayrollRunChain(c.Request.Context(), id, in)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, run)
}

// LeaveRequestChain is the same hop for a leave request.
func (a *API) LeaveRequestChain(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	in, ok := bindChainHop(c)
	if !ok {
		return
	}
	if !a.gateChainHop(c, store.SubjectLeaveRequest, id, in) {
		return
	}

	existing, err := a.Store.GetLeaveRequest(c.Request.Context(), id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	sc, ok := a.requireScope(c)
	if !ok {
		return
	}
	// The same authority rule DecideLeaveRequest enforces, applied to every hop
	// rather than only the last one. A chain that let somebody advance their own
	// request to the desk before approval and only stopped them at the final
	// step would be checking the wrong thing late.
	if !sc.Unrestricted {
		if sc.IsSelf(existing.EmployeeNo) {
			c.JSON(http.StatusForbidden, gin.H{
				"error": "you cannot decide your own leave request",
				"code":  "self_approval",
			})
			return
		}
		if !sc.Manages(existing.EmployeeNo) {
			writeStoreError(c, store.ErrForbidden)
			return
		}
	}
	in.ActorEmployeeNo = a.resolveCallerEmployeeNo(c)

	item, err := a.Store.MoveLeaveRequestChain(c.Request.Context(), id, in)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	// A decided request still emails the employee. Reaching the decision through
	// the chain rather than through /decide must not change what they are told.
	if item != nil && (item.Status == "approved" || item.Status == "rejected") {
		a.notifyLeaveDecision(c, item)
	}
	c.JSON(http.StatusOK, item)
}

// ListPayrollRunApprovals returns one run's approval trail.
func (a *API) ListPayrollRunApprovals(c *gin.Context) {
	a.listApprovals(c, store.SubjectPayrollRun)
}

// ListLeaveRequestApprovals returns one leave request's approval trail.
func (a *API) ListLeaveRequestApprovals(c *gin.Context) {
	a.listApprovals(c, store.SubjectLeaveRequest)
}

func (a *API) listApprovals(c *gin.Context, subject store.ApprovalSubject) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	items, err := a.Store.ListApprovalEvents(c.Request.Context(), subject, id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	// With stored chains on, the stages are those of the version this subject
	// is pinned to, and chain names that version. Off: the code's list, and no
	// chain key.
	stages, pin, err := a.Store.ChainStagesFor(c.Request.Context(), subject, id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	out := gin.H{"items": items, "stages": stages}
	if pin != "" {
		out["chain"] = pin
	}
	c.JSON(http.StatusOK, out)
}
