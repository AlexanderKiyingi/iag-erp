package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/corsenv"
	"github.com/alvor-technologies/iag-platform-go/runtimeenv"
	"github.com/joho/godotenv"
)

type Config struct {
	Environment string
	ServiceName string
	Port        string
	LogLevel    string

	DatabaseURL string
	AutoMigrate bool

	AuthMode                 string
	JWTIssuer                string
	JWKSURL                  string
	Audience                 string
	ServiceClientID          string
	ServiceClientSecret      string
	AuthTokenURL             string
	CORSOrigins              []string
	GatewayAPIPrefix         string
	KafkaBrokers             []string
	KafkaClientID            string
	KafkaOperationsTopic     string
	KafkaNotificationsTopic  string
	EventBusEnabled          bool
	HRBirthdayNotifyEmails   []string
	HRBirthdayDepartmentCode string
	AppName                  string
	// HRAppURL is the HR app's address, for links in reminder emails.
	HRAppURL string

	// HRScopeEnforced narrows every HR endpoint to the caller's own record and
	// reporting tree unless they hold erp.view_all_hr. Off by default: turning
	// it on changes what existing tokens can reach, so it is rolled out after
	// the HR groups have been granted that permission.
	HRScopeEnforced bool

	// HRWorkWeek is the deployment's working weekdays as ISO numbers
	// (1 = Monday … 7 = Sunday). Leave is charged in working days, so this
	// decides what a leave request costs. Defaults to Monday–Friday.
	HRWorkWeek string

	// HRLeaveCheckBasis decides what a new leave request is checked against:
	// "entitlement" (the whole year available from 1 January, the historical
	// behaviour) or "accrual" (only what has been earned by that date).
	HRLeaveCheckBasis string

	// PayrollEnabled exposes the payroll endpoints. Off by default: payroll
	// computes statutory deductions against live pay data, and it should not be
	// reachable anywhere the tax tables have not been reviewed.
	PayrollEnabled bool

	// EmployeeGroupSync pushes HR's working roster to the authentication
	// service's employee group (which carries procurement.request_purchase).
	// Off by default; needs SERVICE_CLIENT_SECRET and an auth build that has
	// PUT /v1/service/groups/employee/members.
	EmployeeGroupSync bool
	// EmployeeGroupSyncInterval is the safety-net full push between the pushes
	// that follow each employee change.
	EmployeeGroupSyncInterval time.Duration

	// UpstreamWarehouse is the store's base URL (no /api/v1), for issuing
	// items to staff from inventory. Empty: not connected.
	UpstreamWarehouse string

	// StaffPaymentsInFinance hands approved staff money to Finance to pay and
	// stops HR's Pay desk paying it (decision 2026-12-21). Off by default.
	StaffPaymentsInFinance bool
	// FinanceClientID is Finance's service sign-in: the only caller of the
	// routes that hand it staff money and take its payments back.
	FinanceClientID string
	// StaffPayeeSync lets Finance read confirmed staff bank and mobile-money
	// details (decision 2026-12-22). Entering and confirming work either way;
	// nothing leaves HR until this is on. Off by default.
	StaffPayeeSync bool
	// StaffPayeeEncryptionKey seals staff account numbers and wallet phones in
	// the database (AES-256-GCM): 32 random bytes, base64 (openssl rand -base64 32).
	// Unset, the service runs but refuses to enter or confirm payment details.
	// The previous key is only for opening what an earlier key sealed while a
	// rotation runs.
	StaffPayeeEncryptionKey         string
	StaffPayeeEncryptionKeyPrevious string
}

func Load() (*Config, error) {
	_ = godotenv.Load()

	env := strings.ToLower(strings.TrimSpace(getenv("ENVIRONMENT", "development")))
	authMode := strings.ToLower(strings.TrimSpace(getenv("AUTH_MODE", "jwt")))
	if authMode != "jwt" {
		return nil, fmt.Errorf("AUTH_MODE must be jwt (got %q)", authMode)
	}

	c := &Config{
		Environment:                     env,
		ServiceName:                     getenv("SERVICE_NAME", "erp"),
		Port:                            getenv("PORT", "4001"),
		LogLevel:                        getenv("LOG_LEVEL", "info"),
		DatabaseURL:                     strings.TrimSpace(os.Getenv("DATABASE_URL")),
		AutoMigrate:                     getenv("AUTO_MIGRATE", "true") != "false",
		AuthMode:                        authMode,
		JWTIssuer:                       getenv("JWT_ISSUER", "http://localhost:3001"),
		JWKSURL:                         getenv("JWKS_URL", "http://localhost:3001/.well-known/jwks.json"),
		Audience:                        getenv("AUDIENCE", "iag.erp"),
		ServiceClientID:                 getenv("SERVICE_CLIENT_ID", "iag-erp"),
		ServiceClientSecret:             os.Getenv("SERVICE_CLIENT_SECRET"),
		CORSOrigins:                     splitCSV(corsenv.Allowlist("http://localhost:3000,http://localhost:8080")),
		GatewayAPIPrefix:                getenv("GATEWAY_API_PREFIX", "/api/v1/erp"),
		KafkaBrokers:                    splitCSV(getenv("KAFKA_BROKERS", "")),
		KafkaClientID:                   getenv("KAFKA_CLIENT_ID", "iag-erp"),
		KafkaOperationsTopic:            getenv("KAFKA_OPERATIONS_TOPIC", "iag.operations"),
		KafkaNotificationsTopic:         getenv("KAFKA_NOTIFICATIONS_TOPIC", "iag.notifications"),
		EventBusEnabled:                 getenv("EVENT_BUS_ENABLED", "true") != "false",
		HRBirthdayNotifyEmails:          splitCSV(getenv("HR_BIRTHDAY_NOTIFY_EMAILS", "")),
		HRBirthdayDepartmentCode:        getenv("HR_BIRTHDAY_DEPARTMENT_CODE", "HR"),
		AppName:                         getenv("APP_NAME", "IAG Platform"),
		HRAppURL:                        strings.TrimRight(getenv("HR_APP_URL", ""), "/"),
		UpstreamWarehouse:               strings.TrimRight(strings.TrimSpace(os.Getenv("UPSTREAM_WAREHOUSE")), "/"),
		StaffPaymentsInFinance:          getenv("STAFF_PAYMENTS_IN_FINANCE", "false") == "true",
		FinanceClientID:                 strings.TrimSpace(getenv("FINANCE_CLIENT_ID", "iag-finance")),
		StaffPayeeSync:                  getenv("STAFF_PAYEE_SYNC_ENABLED", "false") == "true",
		StaffPayeeEncryptionKey:         strings.TrimSpace(os.Getenv("STAFF_PAYEE_ENCRYPTION_KEY")),
		StaffPayeeEncryptionKeyPrevious: strings.TrimSpace(os.Getenv("STAFF_PAYEE_ENCRYPTION_KEY_PREVIOUS")),
		HRScopeEnforced:                 getenv("HR_SCOPE_ENFORCED", "false") == "true",
		HRWorkWeek:                      getenv("HR_WORK_WEEK", "1,2,3,4,5"),
		HRLeaveCheckBasis:               strings.ToLower(getenv("HR_LEAVE_CHECK_BASIS", "entitlement")),
		PayrollEnabled:                  getenv("PAYROLL_ENABLED", "false") == "true",
		EmployeeGroupSync:               getenv("EMPLOYEE_GROUP_SYNC", "false") == "true",
	}

	interval, err := time.ParseDuration(getenv("EMPLOYEE_GROUP_SYNC_INTERVAL", "15m"))
	if err != nil || interval < time.Minute {
		return nil, fmt.Errorf("EMPLOYEE_GROUP_SYNC_INTERVAL must be a duration of at least 1m (got %q)", os.Getenv("EMPLOYEE_GROUP_SYNC_INTERVAL"))
	}
	c.EmployeeGroupSyncInterval = interval

	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	if c.AuthTokenURL == "" {
		c.AuthTokenURL = strings.TrimRight(c.JWTIssuer, "/") + "/oauth/token"
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	if c.IsProduction() {
		if c.HasWildcardCORS() {
			return fmt.Errorf("set ALLOWED_ORIGINS in production (not *)")
		}
		if c.ServiceClientSecret == "" {
			return fmt.Errorf("SERVICE_CLIENT_SECRET is required in production")
		}
		if len(c.ServiceClientSecret) < 16 {
			return fmt.Errorf("SERVICE_CLIENT_SECRET must be at least 16 characters in production")
		}
		if c.AutoMigrate {
			return fmt.Errorf("AUTO_MIGRATE must be false in production (run migrations out of band)")
		}
	}
	return nil
}

func (c Config) IsProduction() bool {
	return c.Environment == "production" || c.Environment == "prod"
}

// StrictRBAC denies access when a verified token carries no permissions
// (fail-closed).
func (c Config) StrictRBAC() bool { return c.HardenedRuntime() }

// HardenedRuntime reports whether production safeguards apply.
//
// The decision lives in shared/platform-go/runtimeenv so there is one copy of
// it. It used to be inlined here, and in twelve other services, which is how
// two of them were missed when the fail-open bug was fixed.
func (c Config) HardenedRuntime() bool {
	return runtimeenv.Hardened(c.Environment)
}

func (c Config) HasWildcardCORS() bool {
	for _, o := range c.CORSOrigins {
		if strings.TrimSpace(o) == "*" {
			return true
		}
	}
	return false
}

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
