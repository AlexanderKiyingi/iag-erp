package handlers

import (
	"net/http"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainhttp"
	"github.com/alvor-technologies/iag-platform-go/middleware"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"

	"iag-erp/backend/internal/auditlog"
	appmw "iag-erp/backend/internal/middleware"
)

type RouterDeps struct {
	API            *API
	Audit          *auditlog.Store
	PlatformAuth   *appmw.PlatformAuth
	CORSOrigins    []string
	StrictRBAC     bool
	PayrollEnabled bool
}

func NewRouter(deps RouterDeps) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(otelgin.Middleware(deps.API.Cfg.ServiceName))
	r.Use(gin.Recovery())
	r.Use(middleware.RequestID())
	r.Use(securityHeaders())
	r.Use(corsMiddleware(deps.CORSOrigins))

	api := deps.API
	if deps.PlatformAuth != nil {
		r.Use(deps.PlatformAuth.AttachPrincipal())
	}
	r.Use(appmw.RequestAudit(deps.Audit))

	r.GET("/health", api.Health)
	r.GET("/healthz", api.Health)
	r.GET("/ready", api.Ready)

	v1 := r.Group("/api/v1")
	if deps.PlatformAuth != nil {
		v1.Use(deps.PlatformAuth.RequireAuth())
	}
	if deps.StrictRBAC {
		v1.Use(appmw.StrictRBAC())
	}
	// Every change that succeeds is written to the change trail (change_trail.go).
	v1.Use(api.changeTrail())
	{
		// APPROVAL_CHAINS_FROM_DB: the shared approval-chains API every service
		// serves to the iag-admin screen and the apps' trackers. The read half
		// is open to any signed-in user; the admin half needs
		// erp.manage_approval_chains, and confirming a payroll change also needs
		// finance.confirm_money_approval_chains and a second person.
		if st := api.Store.ChainStore(); st != nil {
			h := &chainhttp.Handlers{
				Store:   st,
				ActorID: chainActorEmail,
				MayConfirmMoney: func(c *gin.Context) bool {
					return mayConfirmMoneyChains(c)
				},
			}
			h.MountRead(v1)
			h.MountAdmin(v1.Group("", appmw.RequirePermission("erp.manage_approval_chains")))
		}
		v1.GET("/platform/status", appmw.RequireStaff(), api.PlatformStatus)
		v1.GET("/bootstrap", appmw.RequirePermission("erp.view_hr_overview"), api.Bootstrap)

		// Service-readable so other services (warehouse first) can keep a copy
		// of HR's departments keyed by code; ?include_inactive=true for all.
		v1.GET("/departments", appmw.RequireServiceOrPermission("erp.view_employee"), api.ListDepartments)
		v1.GET("/departments/:code", appmw.RequirePermission("erp.view_employee"), api.GetDepartment)
		v1.POST("/departments", appmw.RequirePermission("erp.change_employee"), api.CreateDepartment)
		v1.PATCH("/departments/:code", appmw.RequirePermission("erp.change_employee"), api.UpdateDepartment)

		v1.GET("/employees", appmw.RequirePermission("erp.view_employee"), api.ListEmployees)
		// Service-readable roster for iag-production's operator registry.
		v1.GET("/operator-roster", appmw.RequireServiceOrPermission("erp.view_employee"), api.OperatorRoster)
		v1.GET("/department-roster", appmw.RequireServiceOrPermission("erp.view_employee"), api.DepartmentRoster)
		v1.GET("/people-directory", appmw.RequireServiceOrPermission("erp.view_employee"), api.PeopleDirectory)
		v1.GET("/employees/by-operator/:ref", appmw.RequirePermission("erp.view_employee"), api.GetEmployeeByOperatorRef)
		v1.GET("/employees/by-user/:user_id", appmw.RequirePermission("erp.view_employee"), api.GetEmployeeByUserID)
		v1.POST("/employees", appmw.RequirePermission("erp.change_employee"), api.CreateEmployee)
		v1.POST("/employees/import", appmw.RequirePermission("erp.change_employee"), api.ImportEmployees)
		v1.GET("/employees/:employee_no", appmw.RequirePermission("erp.view_employee"), api.GetEmployee)
		v1.GET("/employees/:employee_no/direct-reports", appmw.RequirePermission("erp.view_employee"), api.ListDirectReports)
		v1.GET("/employees/:employee_no/leave-balance", appmw.RequirePermission("erp.view_leave"), api.GetLeaveBalance)
		v1.PATCH("/employees/:employee_no", appmw.RequirePermission("erp.change_employee"), api.UpdateEmployee)

		// Compensation is read by the employee themselves or by HR, and written
		// only by HR — the handlers narrow further than the permission does.
		v1.GET("/employees/:employee_no/compensation", appmw.RequirePermission("erp.view_compensation"), api.GetCompensation)
		v1.GET("/employees/:employee_no/compensation/history", appmw.RequirePermission("erp.view_compensation"), api.ListCompensationHistory)
		v1.PUT("/employees/:employee_no/compensation", appmw.RequirePermission("erp.change_compensation"), api.SetCompensation)

		v1.GET("/employees/:employee_no/pay-components", appmw.RequirePermission("erp.view_compensation"), api.ListEmployeePayComponents)
		v1.POST("/employees/:employee_no/pay-components", appmw.RequirePermission("erp.change_compensation"), api.AssignPayComponent)
		v1.DELETE("/employees/:employee_no/pay-components/:component_id", appmw.RequirePermission("erp.change_compensation"), api.EndPayComponent)
		v1.GET("/employees/:employee_no/payslips", appmw.RequirePermission("erp.view_payslip"), api.ListEmployeePayslips)

		v1.GET("/leave-types", appmw.RequirePermission("erp.view_leave"), api.ListLeaveTypes)
		v1.GET("/leave-requests", appmw.RequirePermission("erp.view_leave"), api.ListLeaveRequests)
		v1.POST("/leave-requests", appmw.RequirePermission("erp.change_leave"), api.CreateLeaveRequest)
		v1.POST("/leave-requests/import", appmw.RequirePermission("erp.change_leave"), api.ImportLeaveRequests)
		v1.GET("/leave-requests/:id", appmw.RequirePermission("erp.view_leave"), api.GetLeaveRequest)
		v1.PATCH("/leave-requests/:id", appmw.RequirePermission("erp.change_leave"), api.UpdateLeaveRequest)
		v1.POST("/leave-requests/:id/decide", appmw.RequireAnyPermission("erp.approve_leave", "erp.admin.read"), api.DecideLeaveRequest)
		v1.POST("/leave-requests/:id/cancel", appmw.RequirePermission("erp.change_leave"), api.CancelLeaveRequest)
		v1.POST("/leave-requests/:id/reopen", appmw.RequirePermission("erp.approve_leave"), api.ReopenLeaveRequest)
		// The approval desks. Guarded here with the weakest permission any hop
		// can need; the handler raises that to erp.approve_leave for the hops
		// that decide, because route middleware cannot see which desk the body
		// asks for.
		v1.POST("/leave-requests/:id/chain", appmw.RequirePermission("erp.change_leave"), api.LeaveRequestChain)
		v1.GET("/leave-requests/:id/approvals", appmw.RequirePermission("erp.view_leave"), api.ListLeaveRequestApprovals)

		v1.GET("/attendance", appmw.RequirePermission("erp.view_attendance"), api.ListAttendance)
		v1.POST("/attendance", appmw.RequirePermission("erp.change_attendance"), api.UpsertAttendance)
		v1.POST("/attendance/import", appmw.RequirePermission("erp.change_attendance"), api.ImportAttendance)
		v1.POST("/attendance/clock-in", appmw.RequirePermission("erp.change_attendance"), api.ClockIn)
		v1.POST("/attendance/clock-out", appmw.RequirePermission("erp.change_attendance"), api.ClockOut)
		v1.GET("/attendance/punch-attempts", appmw.RequirePermission("erp.view_attendance"), api.ListPunchAttempts)
		v1.POST("/attendance/punch-attempts", appmw.RequirePermission("erp.change_attendance"), api.RecordRefusedPunch)
		v1.DELETE("/attendance/:id", appmw.RequirePermission("erp.change_attendance"), api.DeleteAttendance)
		v1.POST("/attendance/:id/correct", appmw.RequirePermission("erp.change_attendance"), api.CorrectAttendance)
		v1.POST("/attendance/:id/undo-correction", appmw.RequirePermission("erp.change_attendance"), api.UndoAttendanceCorrection)
		v1.POST("/employees/:employee_no/attendance-note", appmw.RequirePermission("erp.change_attendance"), api.AttendanceNote)

		// Recruitment. Not employee-scoped: a candidate is not on the roster,
		// so there is no reporting line to narrow by.
		v1.GET("/recruitment/requisitions", appmw.RequirePermission("erp.view_recruitment"), api.ListRequisitions)
		v1.GET("/recruitment/requisitions/:id", appmw.RequirePermission("erp.view_recruitment"), api.GetRequisition)
		v1.POST("/recruitment/requisitions", appmw.RequirePermission("erp.change_recruitment"), api.CreateRequisition)
		v1.POST("/recruitment/requisitions/:id/status", appmw.RequirePermission("erp.change_recruitment"), api.SetRequisitionStatus)
		v1.PATCH("/recruitment/requisitions/:id", appmw.RequirePermission("erp.change_recruitment"), api.UpdateRequisition)
		v1.GET("/recruitment/applications", appmw.RequirePermission("erp.view_recruitment"), api.ListApplications)
		v1.GET("/recruitment/applications/:id", appmw.RequirePermission("erp.view_recruitment"), api.GetApplication)
		v1.POST("/recruitment/applications", appmw.RequirePermission("erp.change_recruitment"), api.CreateApplication)
		v1.POST("/recruitment/applications/:id/advance", appmw.RequirePermission("erp.change_recruitment"), api.AdvanceApplication)
		v1.PATCH("/recruitment/applications/:id", appmw.RequirePermission("erp.change_recruitment"), api.UpdateApplication)
		// Hiring writes to the roster, so it needs the employee grant too.
		v1.POST("/recruitment/applications/:id/hire", appmw.RequirePermission("erp.change_employee"), api.HireApplicant)

		// Onboarding and offboarding.
		v1.GET("/checklist-templates", appmw.RequirePermission("erp.view_lifecycle"), api.ListChecklistTemplates)
		v1.GET("/checklists", appmw.RequirePermission("erp.view_lifecycle"), api.ListChecklists)
		v1.GET("/checklists/:id", appmw.RequirePermission("erp.view_lifecycle"), api.GetChecklist)
		v1.POST("/checklists", appmw.RequirePermission("erp.change_lifecycle"), api.IssueChecklist)
		v1.POST("/checklists/:id/complete", appmw.RequirePermission("erp.change_lifecycle"), api.CompleteChecklist)
		v1.POST("/checklists/:id/cancel", appmw.RequirePermission("erp.change_lifecycle"), api.CancelChecklist)
		// Ticking an item is done by IT and line managers, not only HR, so it
		// carries the lighter grant.
		v1.POST("/checklist-items/:item_id/status", appmw.RequirePermission("erp.complete_checklist_item"), api.SetChecklistItemStatus)

		// Performance.
		v1.GET("/performance/cycles", appmw.RequirePermission("erp.view_performance"), api.ListReviewCycles)
		v1.POST("/performance/cycles", appmw.RequirePermission("erp.manage_performance"), api.CreateReviewCycle)
		v1.POST("/performance/cycles/:id/status", appmw.RequirePermission("erp.manage_performance"), api.SetReviewCycleStatus)
		v1.PATCH("/performance/cycles/:id", appmw.RequirePermission("erp.manage_performance"), api.UpdateReviewCycle)
		v1.GET("/performance/reviews", appmw.RequirePermission("erp.view_performance"), api.ListReviews)
		v1.GET("/performance/reviews/:id", appmw.RequirePermission("erp.view_performance"), api.GetReview)
		v1.POST("/performance/reviews", appmw.RequirePermission("erp.change_performance"), api.OpenReview)
		v1.POST("/performance/reviews/:id/advance", appmw.RequirePermission("erp.change_performance"), api.AdvanceReview)
		v1.GET("/performance/goals", appmw.RequirePermission("erp.view_performance"), api.ListGoals)
		v1.POST("/performance/goals", appmw.RequirePermission("erp.change_performance"), api.CreateGoal)
		v1.PATCH("/performance/goals/:id", appmw.RequirePermission("erp.change_performance"), api.UpdateGoal)

		v1.GET("/performance/kpis", appmw.RequirePermission("erp.view_performance"), api.ListKPIs)
		v1.POST("/performance/kpis", appmw.RequirePermission("erp.change_performance"), api.CreateKPI)
		v1.PATCH("/performance/kpis/:id", appmw.RequirePermission("erp.change_performance"), api.UpdateKPI)
		v1.POST("/performance/kpis/:id/readings", appmw.RequirePermission("erp.change_performance"), api.RecordKPIReading)
		v1.POST("/performance/reviews/:id/remind", appmw.RequirePermission("erp.change_performance"), api.RemindReview)
		v1.POST("/performance/reviews/:id/calibrate", appmw.RequirePermission("erp.change_performance"), api.CalibrateReview)
		v1.POST("/performance/reviews/:id/reset", appmw.RequirePermission("erp.change_performance"), api.ResetReview)
		// No permission of its own: an employee signs their own review whatever
		// their role. The handler decides who may sign as whom.
		v1.POST("/performance/reviews/:id/sign", api.SignReview)

		// Policies. HR keeps them; everybody signs through /me.
		v1.GET("/policies", appmw.RequirePermission("erp.view_hr_records"), api.ListPolicies)
		v1.GET("/policies/:id", appmw.RequirePermission("erp.view_hr_records"), api.GetPolicy)
		v1.POST("/policies", appmw.RequirePermission("erp.change_hr_records"), api.CreatePolicy)
		v1.PATCH("/policies/:id", appmw.RequirePermission("erp.change_hr_records"), api.UpdatePolicy)
		v1.POST("/policies/:id/remind", appmw.RequirePermission("erp.change_hr_records"), api.RemindPolicy)

		// The caller's own record, found from their login. Signing in is enough.
		v1.GET("/me/sign-offs", api.MySignOffs)
		v1.GET("/me/kpis", api.MyKPIs)
		v1.POST("/me/policies/:id/sign", api.SignPolicy)

		v1.POST("/employees/:employee_no/remind-documents", appmw.RequirePermission("erp.change_employee"), api.RemindDocuments)

		// Disciplinary. Deliberately its own permission pair rather than folded
		// into the general HR grants: these records are read on a need-to-know
		// basis, not by everyone who can see a roster.
		v1.GET("/disciplinary/cases", appmw.RequirePermission("erp.view_disciplinary"), api.ListCases)
		v1.GET("/disciplinary/cases/:id", appmw.RequirePermission("erp.view_disciplinary"), api.GetCase)
		v1.POST("/disciplinary/cases", appmw.RequirePermission("erp.change_disciplinary"), api.OpenCase)
		v1.POST("/disciplinary/cases/:id/advance", appmw.RequirePermission("erp.change_disciplinary"), api.AdvanceCase)

		// Training.
		v1.GET("/training/courses", appmw.RequirePermission("erp.view_training"), api.ListCourses)
		v1.POST("/training/courses", appmw.RequirePermission("erp.change_training"), api.CreateCourse)
		v1.PATCH("/training/courses/:id", appmw.RequirePermission("erp.change_training"), api.UpdateCourse)
		v1.GET("/training/enrolments", appmw.RequirePermission("erp.view_training"), api.ListEnrolments)
		// Who is qualified for which quality-control lab method (026).
		v1.GET("/training/qualifications", appmw.RequireServiceOrPermission("erp.view_training"), api.ListQualifications)
		v1.PUT("/training/courses/:code/qualifies-for", appmw.RequirePermission("erp.change_training"), api.SetCourseQualifiesFor)
		v1.POST("/training/enrolments", appmw.RequirePermission("erp.change_training"), api.Enrol)
		v1.PATCH("/training/enrolments/:id", appmw.RequirePermission("erp.change_training"), api.UpdateEnrolment)

		// Staff requests: trips, claims, advances, loans and letters. No permission
		// of their own: everybody asks, a manager decides without any HR grant, and
		// the store works out who may read, decide and pay each one.
		v1.GET("/holidays", api.ListHolidays)
		v1.POST("/holidays", appmw.RequirePermission("erp.change_hr_records"), api.CreateHoliday)
		v1.POST("/holidays/copy-year", appmw.RequirePermission("erp.change_hr_records"), api.CopyHolidays)
		v1.PATCH("/holidays/:id", appmw.RequirePermission("erp.change_hr_records"), api.UpdateHoliday)
		v1.DELETE("/holidays/:id", appmw.RequirePermission("erp.change_hr_records"), api.DeactivateHoliday)
		// Leave policies and carry-over (migration 033). Everyone reads the
		// policies (the leave form shows the rule); HR changes them.
		v1.GET("/leave-policies", api.ListLeavePolicies)
		v1.POST("/leave-policies", appmw.RequirePermission("erp.change_hr_records"), api.CreateLeavePolicy)
		v1.PATCH("/leave-policies/:id", appmw.RequirePermission("erp.change_hr_records"), api.UpdateLeavePolicy)
		v1.DELETE("/leave-policies/:id", appmw.RequirePermission("erp.change_hr_records"), api.DeactivateLeavePolicy)
		v1.GET("/leave-carry", appmw.RequirePermission("erp.view_employee"), api.ListLeaveCarry)
		v1.POST("/leave-carry/:employee_no", appmw.RequirePermission("erp.change_hr_records"), api.SetLeaveCarry)
		v1.GET("/celebrations/settings", appmw.RequirePermission("erp.change_hr_records"), api.GetCelebrationSettings)
		v1.PATCH("/celebrations/settings", appmw.RequirePermission("erp.change_hr_records"), api.SaveCelebrationSettings)
		v1.POST("/celebrations/send-now", appmw.RequirePermission("erp.change_hr_records"), api.SendCelebrationsNow)
		v1.GET("/celebrations/sent", appmw.RequirePermission("erp.change_hr_records"), api.ListCelebrationsSent)
		v1.GET("/hr-settings", api.GetHRSettings)
		v1.PATCH("/hr-settings", appmw.RequirePermission("erp.change_hr_records"), api.SaveHRSettings)
		// The HR app's own settings (currencies, divisions, payslip items, ...):
		// read by anyone signed in, changed by HR.
		v1.GET("/hr-settings/app", api.ListAppSettings)
		v1.GET("/hr-settings/app/:name", api.GetAppSetting)
		v1.PUT("/hr-settings/app/:name", appmw.RequirePermission("erp.change_hr_records"), api.PutAppSetting)
		// Forms a person saved part-way; only they see them.
		v1.GET("/me/form-drafts", api.ListMyFormDrafts)
		v1.PUT("/me/form-drafts", api.SaveMyFormDraft)
		v1.DELETE("/me/form-drafts/:id", api.DeleteMyFormDraft)
		// The HR app's crash reports: any signed-in person sends theirs; the
		// list is for admins.
		v1.POST("/me/crash-reports", api.SaveMyCrashReports)
		// Who changed what in the other IAG apps. Anyone signed in adds theirs;
		// admins read an app's whole history, others their own part of it.
		v1.POST("/me/app-changes", api.SaveMyAppChanges)
		v1.GET("/app-changes", api.ListAppChanges)
		// The other apps' settings: read by anyone signed in, changed by that
		// app's administrators (checked in the handler, per app).
		v1.GET("/app-settings", api.ListPerAppSettings)
		v1.GET("/app-settings/:name", api.GetPerAppSetting)
		v1.PUT("/app-settings/:name", api.PutPerAppSetting)
		// Emails about a leave request or payroll run, written by the HR app,
		// sent through the notifications service.
		v1.POST("/me/request-emails", api.SendMyRequestEmails)
		// The HR service switches (payroll on/off, record scope, work week, ...).
		// HR changes them; Finance and the Director confirm a critical one going
		// on. The handlers check which desk the caller holds.
		switchReaders := appmw.RequireAnyPermission("erp.change_hr_records", "erp.post_payroll", "erp.approve_payroll")
		v1.GET("/hr-settings/switches", switchReaders, api.ListSwitches)
		// PATCH too: the HR app's request lane forwards GET/POST/PATCH/DELETE only.
		v1.PUT("/hr-settings/switches/:key", appmw.RequirePermission("erp.change_hr_records"), api.SetSwitch)
		v1.PATCH("/hr-settings/switches/:key", appmw.RequirePermission("erp.change_hr_records"), api.SetSwitch)
		v1.POST("/hr-settings/switches/:key/reset", appmw.RequirePermission("erp.change_hr_records"), api.ResetSwitch)
		v1.GET("/hr-settings/switches/:key/history", switchReaders, api.SwitchHistory)
		v1.POST("/hr-settings/switch-changes/:id/:action", switchReaders, api.ActOnSwitchChange)
		v1.GET("/hr-settings/changes", appmw.RequireAnyPermission("erp.change_hr_records", "erp.post_payroll", "erp.approve_payroll"), api.ListSettingChanges)
		v1.POST("/hr-settings/changes/:id/:action", appmw.RequireAnyPermission("erp.change_hr_records", "erp.post_payroll", "erp.approve_payroll"), api.ActOnSettingChange)
		v1.POST("/grievances", appmw.RequirePermission("erp.change_hr_records"), api.RecordGrievance)
		v1.GET("/hr-changes", appmw.RequirePermission("erp.change_hr_records"), api.HRChanges)
		v1.GET("/staff-requests", api.ListStaffRequests)
		v1.POST("/staff-requests", api.CreateStaffRequest)
		v1.GET("/staff-requests/:id", api.GetStaffRequest)
		v1.GET("/staff-requests/:id/receipt", api.StaffRequestReceipt)
		v1.POST("/staff-requests/:id/:action", api.ActOnStaffRequest)
		v1.GET("/payment-vouchers", appmw.RequirePermission("erp.post_payroll"), api.ListVouchers)
		v1.GET("/payment-vouchers/:id", appmw.RequirePermission("erp.post_payroll"), api.GetVoucher)
		v1.POST("/payment-vouchers", appmw.RequirePermission("erp.post_payroll"), api.PayStaffRequests)

		// The roster. A manager plans their own team, HR everybody.
		v1.GET("/roster", api.GetRoster)
		v1.POST("/roster/:action", api.ChangeRoster)

		// Casual workers.
		v1.GET("/casuals", appmw.RequirePermission("erp.view_hr_records"), api.ListCasuals)
		v1.POST("/casuals", appmw.RequirePermission("erp.change_hr_records"), api.SaveCasual)
		v1.PATCH("/casuals/:id", appmw.RequirePermission("erp.change_hr_records"), api.SaveCasual)
		v1.POST("/casuals/:id/:action", appmw.RequirePermission("erp.change_hr_records"), api.ActOnCasual)
		v1.GET("/casual-days", appmw.RequirePermission("erp.view_hr_records"), api.CasualDays)
		v1.GET("/casual-sheet", appmw.RequirePermission("erp.view_hr_records"), api.CasualSheet)
		v1.POST("/casual-sheet", appmw.RequirePermission("erp.change_hr_records"), api.SaveCasualSheet)
		v1.POST("/casual-sheet/approve", appmw.RequirePermission("erp.change_hr_records"), api.ApproveCasualSheet)
		v1.POST("/casual-sheet/approve-waiting", appmw.RequirePermission("erp.change_hr_records"), api.ApproveWaitingCasualDays)
		v1.GET("/casual-wages", appmw.RequireAnyPermission("erp.change_hr_records", "erp.post_payroll"), api.CasualWages)
		v1.POST("/casual-wages/pay", appmw.RequirePermission("erp.post_payroll"), api.PayCasualWages)

		// Staff money paid by Finance (decision 2026-12-21): Finance reads what
		// HR handed it and says what it paid, with its own sign-in only.
		finance := appmw.RequireServiceClient(api.Cfg.FinanceClientID)
		v1.GET("/staff-payments/mode", api.StaffPaymentsMode)
		v1.GET("/finance/staff-payables", finance, api.FinancePayables)
		v1.POST("/finance/staff-payables/paid", finance, api.RecordFinancePayment)
		v1.GET("/finance/hr-vouchers", finance, api.PastVouchers)
		// The PAYE table is Finance's to define; Finance sends it here.
		v1.PUT("/finance/payroll-tax-table", finance, api.ReceiveTaxTable)

		// Contracts and leaving.
		v1.GET("/exits", appmw.RequirePermission("erp.view_employee"), api.ListExits)
		v1.POST("/employees/:employee_no/employment", appmw.RequirePermission("erp.change_employee"), api.ChangeEmployment)
		v1.GET("/employees/:employee_no/employment", appmw.RequirePermission("erp.view_employee"), api.EmploymentHistory)
		v1.POST("/employees/:employee_no/exit", appmw.RequirePermission("erp.change_employee"), api.PlanExit)
		v1.DELETE("/employees/:employee_no/exit", appmw.RequirePermission("erp.change_employee"), api.CancelExit)

		// Around a disciplinary case.
		v1.POST("/disciplinary/cases/:id/notice", appmw.RequirePermission("erp.change_disciplinary"), api.SendCaseNotice)
		v1.POST("/disciplinary/cases/:id/reply", appmw.RequirePermission("erp.change_disciplinary"), api.RecordCaseReply)
		v1.POST("/disciplinary/cases/:id/suspend", appmw.RequirePermission("erp.change_disciplinary"), api.SuspendOnCase)
		v1.POST("/disciplinary/cases/:id/dismissal", appmw.RequirePermission("erp.change_disciplinary"), api.ProposeDismissal)
		v1.GET("/disciplinary/suspensions", appmw.RequirePermission("erp.view_disciplinary"), api.ListSuspensions)
		v1.POST("/disciplinary/suspensions/:id/end", appmw.RequirePermission("erp.change_disciplinary"), api.EndSuspension)
		v1.GET("/disciplinary/dismissals", appmw.RequireAnyPermission("erp.view_disciplinary", "erp.approve_payroll"), api.ListDismissals)
		v1.POST("/disciplinary/dismissals/:id/decide", appmw.RequirePermission("erp.approve_payroll"), api.DecideDismissal)

		// Safety and items issued to staff.
		v1.GET("/safety/incidents", appmw.RequirePermission("erp.view_hr_records"), api.ListIncidents)
		v1.POST("/safety/incidents/:id/close", appmw.RequirePermission("erp.change_hr_records"), api.CloseIncident)
		v1.GET("/safety/medicals", appmw.RequirePermission("erp.view_hr_records"), api.ListMedicals)
		v1.POST("/safety/medicals", appmw.RequirePermission("erp.change_hr_records"), api.RecordMedical)
		v1.GET("/staff-items", appmw.RequirePermission("erp.view_hr_records"), api.ListItems)
		v1.POST("/staff-items", appmw.RequirePermission("erp.change_hr_records"), api.SaveItem)
		v1.PATCH("/staff-items/:id", appmw.RequirePermission("erp.change_hr_records"), api.SaveItem)
		v1.GET("/staff-items/:id/history", appmw.RequirePermission("erp.view_hr_records"), api.ItemHistory)
		v1.POST("/staff-items/:id/issue", appmw.RequirePermission("erp.change_hr_records"), api.IssueItem)
		v1.POST("/staff-items/:id/return", appmw.RequirePermission("erp.change_hr_records"), api.ReturnItem)
		// Issuing from inventory (migration 034): the store's assets and stock.
		v1.GET("/staff-items/inventory", appmw.RequirePermission("erp.change_hr_records"), api.InventoryForIssue)
		v1.POST("/staff-items/issue-from-inventory", appmw.RequirePermission("erp.change_hr_records"), api.IssueFromInventory)
		v1.GET("/staff-gear", appmw.RequirePermission("erp.view_hr_records"), api.ListStockIssues)

		// Interviews and offers.
		v1.GET("/recruitment/applications/:id/detail", appmw.RequirePermission("erp.view_recruitment"), api.ApplicationDetail)
		v1.POST("/recruitment/applications/:id/interviews", appmw.RequirePermission("erp.change_recruitment"), api.ScheduleInterview)
		v1.PATCH("/recruitment/interviews/:id", appmw.RequirePermission("erp.change_recruitment"), api.ScoreInterview)
		v1.POST("/recruitment/applications/:id/offer", appmw.RequirePermission("erp.change_recruitment"), api.SaveOffer)
		v1.POST("/recruitment/applications/:id/restore", appmw.RequirePermission("erp.change_recruitment"), api.RestoreApplication)

		v1.POST("/training/assign", appmw.RequirePermission("erp.change_training"), api.AssignTraining)

		// Everybody's own.
		v1.GET("/me/desk", api.MyDesk)
		v1.POST("/me/notices/read", api.ReadMyNotices)
		v1.PATCH("/me/details", api.UpdateMyDetails)
		v1.POST("/me/cases/:id/reply", api.ReplyToMyCase)
		v1.POST("/me/grievances", api.RaiseGrievance)
		v1.POST("/me/incidents", api.ReportIncident)
		v1.GET("/me/reports", api.ListSavedReports)
		v1.POST("/me/reports", api.SaveReport)
		v1.PATCH("/me/reports/:id", api.SaveReport)
		v1.DELETE("/me/reports/:id", api.DeleteSavedReport)
		v1.POST("/me/report-schedules", api.ScheduleReport)
		v1.DELETE("/me/report-schedules/:id", api.DeleteReportSchedule)
		// Staff self-service (me_self.go): the caller's own record, leave,
		// days and payslips with no HR permission. The employee number is
		// always the caller's own, never read from the request.
		v1.GET("/me/employee", api.MyEmployee)
		v1.GET("/me/leave-requests", api.MyLeaveRequests)
		v1.POST("/me/leave-requests", api.CreateMyLeaveRequest)
		v1.POST("/me/leave-requests/:id/cancel", api.CancelMyLeaveRequest)
		v1.GET("/me/leave-balance", api.MyLeaveBalance)
		v1.GET("/me/leave-types", api.MyLeaveTypes)
		v1.GET("/me/attendance", api.MyAttendance)
		v1.POST("/me/clock-in", api.MyClock(false))
		v1.POST("/me/clock-out", api.MyClock(true))
		v1.POST("/me/punch-check", api.MyPunchCheck)
		v1.POST("/me/punch-attempts", api.RecordMyRefusedPunch)
		v1.GET("/me/documents", api.MyDocuments)
		v1.GET("/me/documents/:id", api.DownloadMyDocument)
		v1.GET("/me/payslips", api.MyPayslips)
		v1.POST("/me/reviews/:id/sign", api.SignMyReview)

		// The generic JSONB module store. Still serves the modules that have
		// not been promoted to a schema (shifts, helpdesk, documents, assets,
		// settings) and stays in place for the promoted ones so no frontend
		// breaks on this change.
		hrModules := v1.Group("/hr/:module", api.oldCaseRecords())
		hrModules.GET("", appmw.RequirePermission("erp.view_hr_records"), api.ListHRModuleRecords)
		hrModules.POST("", appmw.RequirePermission("erp.change_hr_records"), api.CreateHRModuleRecord)
		hrModules.POST("/import", appmw.RequirePermission("erp.change_hr_records"), api.ImportHRModuleRecords)
		hrModules.GET("/:id", appmw.RequirePermission("erp.view_hr_records"), api.GetHRModuleRecord)
		hrModules.PATCH("/:id", appmw.RequirePermission("erp.change_hr_records"), api.UpdateHRModuleRecord)
		hrModules.DELETE("/:id", appmw.RequirePermission("erp.change_hr_records"), api.DeleteHRModuleRecord)

		// Payroll is behind a switch. It computes statutory deductions
		// against live pay data, and it should not be reachable anywhere the
		// seeded tax bands have not been reviewed against the current gazette.
		// Payroll can be switched off in the HR app's Settings (or with
		// PAYROLL_ENABLED). The routes are always there; while it is off they
		// answer 404 payroll_off before any permission is checked.
		pay := v1.Group("/payroll", api.requirePayroll(deps.PayrollEnabled))
		{
			pay.GET("/components", appmw.RequirePermission("erp.view_payroll"), api.ListPayComponentDefinitions)
			pay.GET("/runs", appmw.RequirePermission("erp.view_payroll"), api.ListPayrollRuns)
			pay.GET("/runs/:id", appmw.RequirePermission("erp.view_payroll"), api.GetPayrollRun)
			pay.GET("/runs/:id/payslips", appmw.RequirePermission("erp.view_payroll"), api.ListPayslips)
			pay.POST("/runs", appmw.RequirePermission("erp.run_payroll"), api.CreatePayrollRun)
			pay.GET("/tax-table", appmw.RequirePermission("erp.view_payroll"), api.GetTaxTable)
			// Inside the PayrollEnabled group on purpose: the flag also gates listing,
			// approving and posting, so a run that could be created but never read,
			// approved or posted would be a write-only hole.
			pay.POST("/external-runs", appmw.RequirePermission("erp.run_payroll"), api.RecordExternalPayrollRun)
			pay.POST("/runs/:id/cancel", appmw.RequirePermission("erp.run_payroll"), api.CancelPayrollRun)
			// Approving and posting are separate permissions from running,
			// because separation of duties enforced only inside one grant is
			// separation anybody holding that grant can undo.
			pay.POST("/runs/:id/approve", appmw.RequirePermission("erp.approve_payroll"), api.ApprovePayrollRun)
			pay.POST("/runs/:id/post", appmw.RequirePermission("erp.post_payroll"), api.PostPayrollRun)
			// The approval desks. Guarded here with erp.run_payroll, the
			// weakest permission any hop can need; the handler raises that to
			// erp.approve_payroll for CEO sign-off and erp.post_payroll for the
			// Finance release, because route middleware runs before the body is
			// read and cannot know which desk is being asked for.
			pay.POST("/runs/:id/chain", appmw.RequirePermission("erp.run_payroll"), api.PayrollRunChain)
			pay.GET("/runs/:id/approvals", appmw.RequirePermission("erp.view_payroll"), api.ListPayrollRunApprovals)
		}

		v1.GET("/reports", appmw.RequirePermission("erp.view_hr_overview"), api.HRReport)

		v1.GET("/worksites", appmw.RequirePermission("erp.view_hr_overview"), api.ListWorksites)
		v1.GET("/setup-items", appmw.RequirePermission("erp.view_hr_records"), api.ListSetupItems)
		v1.POST("/setup-items", appmw.RequirePermission("erp.change_hr_records"), api.CreateSetupItem)
		v1.PATCH("/setup-items/:id", appmw.RequirePermission("erp.change_hr_records"), api.UpdateSetupItem)
		v1.DELETE("/setup-items/:id", appmw.RequirePermission("erp.change_hr_records"), api.DeleteSetupItem)

		// Attachments. Guarded by the HR record permissions rather than by
		// permissions of their own: a file is evidence for a record, and
		// whoever may read the record may read what is attached to it. A
		// separate grant would be a second answer to the same question.
		v1.GET("/attachments", appmw.RequirePermission("erp.view_hr_records"), api.ListAttachments)
		v1.POST("/attachments", appmw.RequirePermission("erp.change_hr_records"), api.UploadAttachments)
		v1.GET("/attachments/:id", appmw.RequirePermission("erp.view_hr_records"), api.DownloadAttachment)
		v1.DELETE("/attachments/:id", appmw.RequirePermission("erp.change_hr_records"), api.DeleteAttachment)
		v1.PATCH("/attachments/:id", appmw.RequirePermission("erp.change_hr_records"), api.PublishAttachment)
		// Internal audit. Reads: auditing.view or auditing.manage.
		auditRead := appmw.RequireAnyPermission("auditing.view", "auditing.manage")
		auditWrite := appmw.RequirePermission("auditing.manage")
		v1.GET("/audit/:module", auditRead, api.ListAudit)
		v1.POST("/audit/:module", auditWrite, api.CreateAudit)
		v1.GET("/audit/:module/:id", auditRead, api.GetAudit)
		v1.PATCH("/audit/:module/:id", auditWrite, api.UpdateAudit)
		v1.GET("/audit/:module/:id/history", auditRead, api.AuditHistory)
		v1.GET("/audit-trail", appmw.RequirePermission("erp.view_hr_records"), api.ListChangeTrail)

		v1.GET("/integrations/status", appmw.RequirePermission("erp.view_hr_overview"), api.IntegrationStatus)
		v1.POST("/integrations/production-orders/webhook", appmw.RequirePermission("erp.change_production_order"), api.ProductionOrderWebhook)
		v1.GET("/production-orders", api.ListProductionOrders)
		v1.POST("/production-orders", appmw.RequirePermission("erp.change_production_order"), api.CreateProductionOrder)
		v1.PATCH("/production-orders/:po_num", appmw.RequirePermission("erp.change_production_order"), api.UpdateProductionOrder)
		v1.DELETE("/production-orders/:po_num", appmw.RequirePermission("erp.change_production_order"), api.DeleteProductionOrder)

		admin := v1.Group("/admin")
		adminRead := admin.Group("")
		adminRead.Use(appmw.RequirePermission("erp.admin.read"))
		{
			adminRead.GET("/audit-logs", api.ListAPIAuditLogs)
			adminRead.GET("/monitoring/summary", api.MonitoringSummary)
			adminRead.GET("/config", api.AdminConfig)
			adminRead.GET("/settings", api.AdminSettings)
			adminRead.GET("/integrations/calls", api.ListIntegrationCalls)
			adminRead.GET("/crash-reports", api.ListCrashReports)
			adminRead.POST("/jobs/leave-reconcile", api.ReconcileLeaveStatuses)
			adminRead.POST("/jobs/birthday-reminders", api.RunBirthdayReminders)
		}
	}

	return r
}

func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Next()
	}
}

func corsMiddleware(origins []string) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(origins))
	for _, o := range origins {
		allowed[strings.TrimSpace(o)] = struct{}{}
	}
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if origin != "" {
			if _, ok := allowed["*"]; ok {
				c.Header("Access-Control-Allow-Origin", "*")
			} else if _, ok := allowed[origin]; ok {
				c.Header("Access-Control-Allow-Origin", origin)
				c.Header("Vary", "Origin")
			}
		}
		if c.Request.Method == http.MethodOptions {
			c.Header("Access-Control-Allow-Methods", "GET,POST,PATCH,PUT,DELETE,OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Authorization,Content-Type,X-Request-Id")
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// chainActorEmail is who a chain change is recorded against: the caller's
// email from the token.
func chainActorEmail(c *gin.Context) string {
	if claims, ok := appmw.PlatformClaims(c); ok && claims != nil {
		return strings.TrimSpace(claims.Email)
	}
	return ""
}

// mayConfirmMoneyChains is the stricter half of the check: being staff is not
// enough to confirm a change to a chain that moves money, the grant itself is.
func mayConfirmMoneyChains(c *gin.Context) bool {
	const code = "finance.confirm_money_approval_chains"
	claims, ok := appmw.PlatformClaims(c)
	if !ok || claims == nil {
		return appmw.AllowsPermission(c, code) // no token: local, as everywhere else
	}
	return claims.IsSuperuser || claims.HasPermission(code)
}
