package handlers

import (
	"github.com/alvor-technologies/iag-platform-go/settings"

	"iag-erp/backend/internal/config"
)

// hiddenSettings are variables this service reads that IAG Admin does not
// list: secrets it must never show and platform plumbing (ports, audiences,
// topics, migrations) nobody should change from a settings page.
// settings_test.go fails when the service reads a variable that is in neither
// list.
var hiddenSettings = []string{
	"ENVIRONMENT", "SERVICE_NAME", "PORT", "LOG_LEVEL", "DATABASE_URL", "REDIS_URL", "AUTO_MIGRATE",
	"AUTH_MODE", "JWT_ISSUER", "JWKS_URL", "AUDIENCE", "SERVICE_CLIENT_ID", "SERVICE_CLIENT_SECRET",
	"GATEWAY_API_PREFIX", "KAFKA_CLIENT_ID", "KAFKA_OPERATIONS_TOPIC", "KAFKA_NOTIFICATIONS_TOPIC",
	"FINANCE_CLIENT_ID", "ERP_SERVICE_CALLERS",
}

// SettingsRegistry describes HR's settings for IAG Admin
// (GET /api/v1/admin/settings).
func SettingsRegistry(c *config.Config) *settings.Registry {
	return settings.New("iag-erp",
		// Approvals
		settings.Setting{
			Key: "APPROVAL_CHAINS_FROM_DB", Group: "Approvals", Kind: settings.Bool, Default: "false",
			Label:       "Use the approval chains set in IAG Admin",
			Description: "Approvals follow the chains admins edit in IAG Admin (who approves, in what order, above which amounts), each record keeping the chain version it started on. Off: the built-in rules apply. Turn on one service at a time after a rehearsal.",
			Critical:    true,
			Current:     func() any { return c.ApprovalChainsFromDB },
		},

		// Payroll and staff money
		settings.Setting{
			Key: "PAYROLL_ENABLED", Group: "Payroll and staff money", Kind: settings.Bool, Default: "false",
			Label:       "Payroll is available",
			Description: "Off: the payroll screens and calculations are closed. Keep off until the 2026 PAYE tax bands are confirmed.",
			Critical:    true,
			Current:     func() any { return c.PayrollEnabled },
		},
		settings.Setting{
			Key: "STAFF_PAYMENTS_IN_FINANCE", Group: "Payroll and staff money", Kind: settings.Bool, Default: "false",
			Label:       "Finance pays all staff money",
			Description: "On: approved staff money is handed to Finance to pay and HR's Pay desk stops paying it. Off: HR's Pay desk pays it.",
			Critical:    true,
			ConnectsTo:  "finance",
			Current:     func() any { return c.StaffPaymentsInFinance },
		},

		// Access to HR records
		settings.Setting{
			Key: "HR_SCOPE_ENFORCED", Group: "Access to HR records", Kind: settings.Bool, Default: "false",
			Label:       "Staff see only their own records and their team",
			Description: "On: everyone without the view-all-HR permission is limited to their own record and reporting tree. Grant that permission to the HR groups first.",
			Critical:    true,
			Current:     func() any { return c.HRScopeEnforced },
		},

		// Attendance
		settings.Setting{
			Key: "CLOCK_GEOFENCE_ENFORCED", Group: "Attendance", Kind: settings.Bool, Default: "false",
			Label:       "Refuse clock-ins from outside a work site",
			Description: "On: a punch outside every site, block and route fence is refused unless a supervisor gives a reason. Off: it is kept and flagged for HR. Check every site has a fence first.",
			Critical:    true,
			Current:     func() any { return c.ClockGeofenceEnforced },
		},

		// Leave
		settings.Setting{
			Key: "HR_WORK_WEEK", Group: "Leave", Kind: settings.List, Default: "1,2,3,4,5",
			Label:       "Working days of the week",
			Description: "Weekday numbers, 1 = Monday to 7 = Sunday. Leave is charged in working days.",
			Current:     func() any { return c.HRWorkWeek },
		},
		settings.Setting{
			Key: "HR_LEAVE_CHECK_BASIS", Group: "Leave", Kind: settings.Choice, Default: "entitlement",
			Choices:     []string{"entitlement", "accrual"},
			Label:       "Check leave requests against",
			Description: "Entitlement: the whole year's leave is available from 1 January. Accrual: only what has been earned by that date.",
			Current:     func() any { return c.HRLeaveCheckBasis },
		},

		// Birthdays and reminders
		settings.Setting{
			Key: "HR_BIRTHDAY_NOTIFY_EMAILS", Group: "Birthdays and reminders", Kind: settings.Emails,
			Label:       "Send birthday reminders to",
			Description: "Unset: no birthday reminder emails are sent.",
			Current:     func() any { return c.HRBirthdayNotifyEmails },
		},
		settings.Setting{
			Key: "HR_BIRTHDAY_DEPARTMENT_CODE", Group: "Birthdays and reminders", Kind: settings.Text, Default: "HR",
			Label:       "Department that sends birthday messages",
			Description: "Code of the department the birthday reminders come from.",
			Current:     func() any { return c.HRBirthdayDepartmentCode },
		},
		settings.Setting{
			Key: "APP_NAME", Group: "Birthdays and reminders", Kind: settings.Text, Default: "IAG Platform",
			Label:   "Name shown in reminder emails",
			Current: func() any { return c.AppName },
		},

		// Staff roster
		settings.Setting{
			Key: "EMPLOYEE_GROUP_SYNC", Group: "Staff roster", Kind: settings.Bool, Default: "false",
			Label:       "Keep the sign-in system's employee group in step with HR",
			Description: "On: HR's working roster is pushed to the authentication service, which gives employees the right to request purchases.",
			ConnectsTo:  "platform",
			Current:     func() any { return c.EmployeeGroupSync },
		},
		settings.Setting{
			Key: "EMPLOYEE_GROUP_SYNC_INTERVAL", Group: "Staff roster", Kind: settings.Duration, Default: "15m",
			Label:       "Full roster push every",
			Description: "Safety-net push between the pushes that follow each employee change. At least one minute.",
			ConnectsTo:  "platform",
			Current:     func() any { return c.EmployeeGroupSyncInterval.String() },
		},

		// Events
		settings.Setting{
			Key: "EVENT_BUS_ENABLED", Group: "Events", Kind: settings.Bool, Default: "true",
			Label:       "Publish events",
			Description: "Announce HR changes on the event bus for other tools to follow. Off: HR works alone.",
			Current:     func() any { return c.EventBusEnabled },
		},

		// Connections
		settings.Setting{Key: "UPSTREAM_WAREHOUSE", Group: "Connections", Kind: settings.Address, ConnectsTo: "warehouse",
			Label: "Warehouse address", Description: "Used to issue items to staff from stock. Unset: not connected.",
			Current: func() any { return c.UpstreamWarehouse }},
		settings.Setting{Key: "HR_APP_URL", Group: "Connections", Kind: settings.Address,
			Label: "HR app address", Description: "Used for links in reminder emails.",
			Current: func() any { return c.HRAppURL }},
		settings.Setting{Key: "KAFKA_BROKERS", Group: "Connections", Kind: settings.Address,
			Label: "Event bus", Current: func() any { return c.KafkaBrokers }},
		settings.Setting{Key: "CORS_ALLOWED_ORIGINS", Group: "Connections", Kind: settings.List,
			Label: "Web apps allowed to call HR", Description: "ALLOWED_ORIGINS and other older names are read too.",
			Current: func() any { return c.CORSOrigins }},
	)
}
