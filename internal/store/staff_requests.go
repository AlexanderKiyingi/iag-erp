package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// What staff ask for: a trip, an allowance, money back for an expense, an
// advance, a loan, a letter. They share one record, one trail and one set of
// rules: the next desk is decided here, nobody decides what they gain from, and
// the amounts are worked out here from HR's rates, never taken from the browser.

const (
	stageManager  = "manager"
	stageHR       = "hr"
	stageFinance  = "finance"
	stageDirector = "director"
	stageToPay    = "to_pay"
	stagePaid     = "paid"
	stageAccounts = "accounts"
	stageClosed   = "closed"
	stageApproved = "approved"
	stageDeclined = "declined"
	stageWithdrew = "withdrawn"
)

var requestPrefixes = map[string]string{
	"trip": "TRV", "allowance": "ALW", "expense": "EXP", "advance": "ADV", "loan": "LOAN", "letter": "LET",
}

// Desk is who is asking, and which desks they sit at.
type Desk struct {
	EmployeeNo            string
	HR, Finance, Director bool
	// Pay may see what people earn. Overtime gives an hourly rate away.
	Pay  bool
	Team []string
}

func (d Desk) seesAll() bool { return d.HR || d.Finance || d.Director }

func (d Desk) leads(no string) bool { return no != "" && slices.Contains(d.Team, no) }

type RequestLine struct {
	EmployeeNo string     `json:"employee_no,omitempty"`
	CasualID   *uuid.UUID `json:"casual_id,omitempty"`
	Name       string     `json:"name"`
	Quantity   float64    `json:"quantity"`
	// Amount is nil when the reader may not see it.
	Amount *float64 `json:"amount"`
}

type RequestEvent struct {
	Action    string    `json:"action"`
	ToStage   string    `json:"to_stage"`
	Note      string    `json:"note"`
	ActorName string    `json:"actor_name"`
	At        time.Time `json:"at"`
}

type TripAccounts struct {
	Given    float64 `json:"given"`
	Spent    float64 `json:"spent"`
	Returned bool    `json:"returned"`
	Report   string  `json:"report"`
	FiledOn  string  `json:"filed_on"`
	File     string  `json:"file,omitempty"`
}

type StaffRequest struct {
	ID           uuid.UUID      `json:"id"`
	RequestNo    string         `json:"request_no"`
	Kind         string         `json:"kind"`
	EmployeeNo   string         `json:"employee_no"`
	EmployeeName string         `json:"employee_name"`
	Title        string         `json:"title"`
	Note         string         `json:"note"`
	StartsOn     string         `json:"starts_on"`
	EndsOn       string         `json:"ends_on"`
	Amount       *float64       `json:"amount"`
	Taxable      bool           `json:"taxable"`
	Details      map[string]any `json:"details"`
	Stage        string         `json:"stage"`
	WaitingOn    string         `json:"waiting_on"`
	VoucherNo    string         `json:"voucher_no"`
	PaidOn       string         `json:"paid_on"`
	HasReceipt   bool           `json:"has_receipt"`
	Accounts     *TripAccounts  `json:"accounts,omitempty"`
	// AccountsDue is when a traveller has to account for a trip, once it is over.
	AccountsDue string         `json:"accounts_due,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	Lines       []RequestLine  `json:"lines"`
	Events      []RequestEvent `json:"events,omitempty"`
	// CanDecide is whether the reader is who this is waiting for.
	CanDecide bool `json:"can_decide"`
	Mine      bool `json:"mine"`
	// ApprovedByMe: the reader approved it at some desk, so they may not pay it.
	ApprovedByMe bool `json:"approved_by_me"`
	// AssignedTo is who HR handed it to when the manager could not decide.
	AssignedTo string `json:"assigned_to,omitempty"`

	managerNo string
	receiptID *uuid.UUID
	// filedBy asked for it; HR filing for somebody else may not then decide it.
	filedBy string
	// approvers approved it at one desk or another.
	approvers []string
}

// gains is true for everybody who gets something out of it.
func (r *StaffRequest) gains(no string) bool {
	if no == "" {
		return false
	}
	return r.EmployeeNo == no || slices.ContainsFunc(r.Lines, func(l RequestLine) bool { return l.EmployeeNo == no })
}

func (r *StaffRequest) decidableBy(d Desk) bool {
	if d.EmployeeNo == "" || r.gains(d.EmployeeNo) || r.filedBy == d.EmployeeNo {
		return false
	}
	switch r.Stage {
	case stageManager:
		// With nobody left to ask, HR decides in the manager's place.
		return r.managerNo == d.EmployeeNo || (r.managerNo == "" && d.HR)
	case stageHR:
		return d.HR
	case stageFinance, stageAccounts:
		return d.Finance
	case stageDirector:
		return d.Director
	}
	return false
}

const requestSelect = `SELECT r.id, r.request_no, r.kind, e.employee_no, TRIM(e.first_name || ' ' || e.last_name),
	r.title, r.note, r.starts_on::text, r.ends_on::text, r.amount, r.taxable, r.details, r.stage,
	CASE r.stage WHEN 'manager' THEN COALESCE(TRIM(m.first_name || ' ' || m.last_name), '') ELSE '' END,
	COALESCE(m.employee_no, ''), COALESCE(v.voucher_no, NULLIF(r.finance_payment_no, ''), ''), COALESCE(r.paid_on::text, ''),
	r.receipt_id, r.accounts, r.created_at, r.updated_at,
	(SELECT COALESCE(json_agg(json_build_object('employee_no', le.employee_no, 'casual_id', l.casual_id,
	        'name', COALESCE(TRIM(le.first_name || ' ' || le.last_name), cw.name), 'quantity', l.quantity, 'amount', l.amount)
	        ORDER BY COALESCE(le.first_name, cw.name)), '[]')
	 FROM erp_staff_request_lines l LEFT JOIN erp_employees le ON le.id = l.employee_id
	 LEFT JOIN erp_casual_workers cw ON cw.id = l.casual_id WHERE l.request_id = r.id),
	COALESCE((SELECT ev.actor_employee_no FROM erp_staff_request_events ev WHERE ev.request_id = r.id ORDER BY ev.created_at LIMIT 1), ''),
	(SELECT COALESCE(array_agg(DISTINCT ev.actor_employee_no), '{}') FROM erp_staff_request_events ev
	 WHERE ev.request_id = r.id AND ev.action = 'approved' AND ev.actor_employee_no <> ''),
	COALESCE(TRIM(ax.first_name || ' ' || ax.last_name), '')
	FROM erp_staff_requests r JOIN erp_employees e ON e.id = r.employee_id
	LEFT JOIN erp_employees ax ON ax.employee_no = NULLIF(r.assigned_to_employee_no, '') AND ax.status <> 'terminated'
	-- The manager who decides is the nearest one up who has not left.
	LEFT JOIN LATERAL (
	    WITH RECURSIVE up AS (
	        SELECT u.id, u.manager_id, u.status, 1 AS depth FROM erp_employees u WHERE u.id = e.manager_id
	      UNION ALL
	        SELECT u.id, u.manager_id, u.status, up.depth + 1 FROM erp_employees u JOIN up ON u.id = up.manager_id
	        WHERE up.status = 'terminated' AND up.depth < 10
	    )
	    SELECT id FROM up WHERE status <> 'terminated' AND id <> e.id ORDER BY depth LIMIT 1
	) am ON true
	LEFT JOIN erp_employees m ON m.id = COALESCE(ax.id, am.id) LEFT JOIN erp_payment_vouchers v ON v.id = r.voucher_id`

func scanRequest(row pgx.Row) (*StaffRequest, error) {
	var r StaffRequest
	var details, accounts, lines []byte
	var amount float64
	err := row.Scan(&r.ID, &r.RequestNo, &r.Kind, &r.EmployeeNo, &r.EmployeeName, &r.Title, &r.Note, &r.StartsOn,
		&r.EndsOn, &amount, &r.Taxable, &details, &r.Stage, &r.WaitingOn, &r.managerNo, &r.VoucherNo, &r.PaidOn,
		&r.receiptID, &accounts, &r.CreatedAt, &r.UpdatedAt, &lines, &r.filedBy, &r.approvers, &r.AssignedTo)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.Amount, r.Details, r.HasReceipt = &amount, scanAttrs(details), r.receiptID != nil
	if len(accounts) > 0 {
		if err := json.Unmarshal(accounts, &r.Accounts); err != nil {
			return nil, err
		}
	}
	return &r, json.Unmarshal(lines, &r.Lines)
}

// showTo prepares a request for its reader: who it waits for, whether they may
// decide it, and without money they should not see. Someone on a group claim
// sees their own line, not their colleagues'. Overtime is hours times pay, so
// its money is only for those who may see pay, and for the person themselves.
func (r *StaffRequest) showTo(d Desk) {
	r.CanDecide, r.Mine = r.decidableBy(d), r.gains(d.EmployeeNo)
	r.ApprovedByMe = d.EmployeeNo != "" && slices.Contains(r.approvers, d.EmployeeNo)
	if r.Stage == stageManager && r.managerNo == "" {
		r.WaitingOn = "HR"
	}
	if label := map[string]string{stageHR: "HR", stageFinance: "Finance", stageAccounts: "Finance", stageToPay: "Finance", stageDirector: "Director"}[r.Stage]; label != "" {
		r.WaitingOn = label
	}
	owner := d.seesAll() || r.EmployeeNo == d.EmployeeNo || d.leads(r.EmployeeNo) || r.managerNo == d.EmployeeNo
	if !owner {
		r.Lines = slices.DeleteFunc(r.Lines, func(l RequestLine) bool { return l.EmployeeNo != d.EmployeeNo && !d.leads(l.EmployeeNo) })
	}
	var total float64
	hidden := false
	for i := range r.Lines {
		if r.Details["basis"] == "overtime" && !d.Pay && r.Lines[i].EmployeeNo != d.EmployeeNo {
			r.Lines[i].Amount, hidden = nil, true
		} else {
			total += *r.Lines[i].Amount
		}
	}
	if hidden {
		r.Amount = nil
	} else if len(r.Lines) > 0 {
		r.Amount = &total
	}
}

// canRead mirrors the WHERE in ListStaffRequests.
func (r *StaffRequest) canRead(d Desk) bool {
	return d.seesAll() || r.gains(d.EmployeeNo) || d.leads(r.EmployeeNo) ||
		(r.Stage == stageManager && r.managerNo != "" && r.managerNo == d.EmployeeNo) ||
		slices.ContainsFunc(r.Lines, func(l RequestLine) bool { return d.leads(l.EmployeeNo) })
}

// ListStaffRequests is what this person may see, newest first. `mine` narrows it
// to what is theirs whatever desk they sit at.
func (s *Store) ListStaffRequests(ctx context.Context, d Desk, mine bool) ([]StaffRequest, error) {
	who := append([]string{d.EmployeeNo}, d.Team...)
	if mine {
		who = who[:1]
	}
	settings, err := s.HRSettings(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, requestSelect+` WHERE ($1 OR e.employee_no = ANY($2) OR EXISTS (
		SELECT 1 FROM erp_staff_request_lines l JOIN erp_employees le ON le.id = l.employee_id
		WHERE l.request_id = r.id AND le.employee_no = ANY($2))
		OR (NOT $4 AND r.stage = 'manager' AND m.employee_no = $3))
		ORDER BY r.created_at DESC LIMIT 2000`, d.seesAll() && !mine, who, d.EmployeeNo, mine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StaffRequest{}
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.setAccountsDue(ctx, &out[i], settings); err != nil {
			return nil, err
		}
		out[i].showTo(d)
	}
	return out, nil
}

func (s *Store) loadRequest(ctx context.Context, q querier, id uuid.UUID, lock bool) (*StaffRequest, error) {
	if lock {
		if _, err := q.Exec(ctx, `SELECT 1 FROM erp_staff_requests WHERE id = $1 FOR UPDATE`, id); err != nil {
			return nil, err
		}
	}
	return scanRequest(q.QueryRow(ctx, requestSelect+` WHERE r.id = $1`, id))
}

func (s *Store) GetStaffRequest(ctx context.Context, id uuid.UUID, d Desk) (*StaffRequest, error) {
	r, err := s.loadRequest(ctx, s.pool, id, false)
	if err != nil {
		return nil, err
	}
	// Not "forbidden": that would say it exists.
	if !r.canRead(d) {
		return nil, ErrNotFound
	}
	raw, err := jsonRows(ctx, s.pool, `
		SELECT ev.action, ev.to_stage, ev.note, COALESCE(TRIM(e.first_name || ' ' || e.last_name), '') AS actor_name, ev.created_at AS at
		FROM erp_staff_request_events ev LEFT JOIN erp_employees e ON e.employee_no = ev.actor_employee_no
		WHERE ev.request_id = $1 ORDER BY ev.created_at`, id)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &r.Events); err != nil {
		return nil, err
	}
	settings, err := s.HRSettings(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.setAccountsDue(ctx, r, settings); err != nil {
		return nil, err
	}
	r.showTo(d)
	return r, nil
}

func (s *Store) setAccountsDue(ctx context.Context, r *StaffRequest, settings HRSettings) error {
	if r.Kind != "trip" || r.Stage != stagePaid || r.EndsOn >= todayHR().Format(dayLayout) {
		return nil
	}
	// The per diem needs no receipts: only travel money is accounted for.
	if travel, _ := r.Details["travel"].(float64); travel <= 0 {
		return nil
	}
	due, err := parseDay(r.EndsOn)
	if err != nil {
		return err
	}
	due, err = s.addWorkingDays(ctx, due, settings.AccountDays)
	r.AccountsDue = due.Format(dayLayout)
	return err
}

// addWorkingDays is the day n working days after this one.
func (s *Store) addWorkingDays(ctx context.Context, day time.Time, n int) (time.Time, error) {
	// Long enough for n working days behind any run of holidays.
	holidays, err := s.Holidays(ctx, day, day.AddDate(0, 0, n*3+30))
	if err != nil {
		return day, err
	}
	week := s.workingWeek()
	for i := 0; n > 0 && i < n*3+400; i++ {
		day = day.AddDate(0, 0, 1)
		if _, off := holidays[day.Format(dayLayout)]; week[day.Weekday()] && !off {
			n--
		}
	}
	return day, nil
}

// ---------------------------------------------------------------------------
// Asking
// ---------------------------------------------------------------------------

type TripInput struct {
	Zone        string  `json:"zone"`
	Transport   string  `json:"transport"`
	Fares       float64 `json:"fares"`
	Km          float64 `json:"km"`
	LodgingPaid bool    `json:"lodging_paid"`
	MealsGiven  bool    `json:"meals_given"`
}

type StaffRequestInput struct {
	Kind       string     `json:"kind"`
	EmployeeNo string     `json:"employee_no"`
	Title      string     `json:"title"`
	Note       string     `json:"note"`
	StartsOn   string     `json:"starts_on"`
	EndsOn     string     `json:"ends_on"`
	Amount     float64    `json:"amount"`
	Months     int        `json:"months"`
	ShowPay    bool       `json:"show_pay"`
	Trip       *TripInput `json:"trip"`
	Lines      []struct {
		EmployeeNo string     `json:"employee_no"`
		CasualID   *uuid.UUID `json:"casual_id"`
		Quantity   float64    `json:"quantity"`
	} `json:"lines"`
	Receipt *FileInput `json:"receipt"`
}

// FileInput is a file sent along with a form, already decoded.
type FileInput struct {
	Name    string `json:"name"`
	DataURL string `json:"data_url"`
	MIME    string `json:"-"`
	Content []byte `json:"-"`
}

// TripCost is the per diem for the nights away, and the fares. The day of
// return is worth half a day, and so is a trip without a night. A night with
// the lodging paid is worth half; meals provided take off another 30%.
func TripCost(rate float64, nights int, t TripInput, perKm float64) (perDiem, travel float64) {
	share := 1.0
	if t.LodgingPaid {
		share -= 0.5
	}
	if t.MealsGiven {
		share -= 0.3
	}
	perDiem = math.Round(rate * share * (float64(nights) + 0.5))
	return perDiem, math.Round(t.Fares + t.Km*perKm)
}

// hoursPerMonth turns a monthly salary into an hourly one: 40 hours a week.
const hoursPerMonth = 40.0 * 52 / 12

func (s *Store) CreateStaffRequest(ctx context.Context, in StaffRequestInput, d Desk) (*StaffRequest, error) {
	prefix := requestPrefixes[in.Kind]
	in.Title, in.Note = strings.TrimSpace(in.Title), strings.TrimSpace(in.Note)
	if prefix == "" || d.EmployeeNo == "" {
		return nil, ErrBadInput
	}
	if in.Note == "" {
		return nil, refuse("say what it is for")
	}
	owner := strings.TrimSpace(in.EmployeeNo)
	if owner == "" {
		owner = d.EmployeeNo
	}
	// Asking in somebody else's name is HR's to do. A group claim is the
	// supervisor's own request, with their people on its lines.
	if owner != d.EmployeeNo && !d.HR {
		return nil, ErrForbidden
	}
	settings, err := s.HRSettings(ctx)
	if err != nil {
		return nil, err
	}
	today := todayHR()
	if in.StartsOn == "" {
		in.StartsOn = today.Format(dayLayout)
	}
	if in.EndsOn == "" {
		in.EndsOn = in.StartsOn
	}
	from, err := parseDay(in.StartsOn)
	if err != nil {
		return nil, err
	}
	to, err := parseDay(in.EndsOn)
	if err != nil {
		return nil, err
	}
	if to.Before(from) {
		return nil, refuse("the last day is before the first")
	}

	var id uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		p, err := findStaffer(ctx, tx, owner)
		if err != nil {
			return err
		}
		if p.status == "terminated" {
			return refuse("%s no longer works here", p.name)
		}
		amount, taxable, details := 0.0, false, map[string]any{}
		type line struct {
			employee, casual *uuid.UUID
			quantity, amount float64
		}
		var lines []line

		switch in.Kind {
		case "trip":
			if in.Title == "" || in.Trip == nil {
				return ErrBadInput
			}
			t := *in.Trip
			if t.Fares < 0 || t.Km < 0 {
				return ErrBadInput
			}
			i := slices.IndexFunc(settings.PerDiem, func(z PerDiemRate) bool { return z.Zone == t.Zone })
			if i < 0 {
				return ErrBadInput
			}
			rate := settings.PerDiem[i].Staff
			if p.isManager {
				rate = settings.PerDiem[i].Managers
			}
			if rate <= 0 {
				return refuse("HR has not set a per diem for %s yet", t.Zone)
			}
			perKm := 0.0
			if t.Km > 0 {
				for _, a := range settings.Allowances {
					if a.Name == "Mileage" {
						perKm = a.Rate
					}
				}
				if perKm <= 0 {
					return refuse("HR has not set a rate for Mileage yet")
				}
			}
			if err := s.tripClashes(ctx, tx, p, from, to, settings); err != nil {
				return err
			}
			nights := int(to.Sub(from).Hours() / 24)
			perDiem, travel := TripCost(rate, nights, t, perKm)
			amount = perDiem + travel
			raw, _ := json.Marshal(t)
			_ = json.Unmarshal(raw, &details)
			details["nights"], details["per_diem"], details["travel"], details["rate"] = nights, perDiem, travel, rate

		case "allowance":
			i := slices.IndexFunc(settings.Allowances, func(a AllowanceType) bool { return a.Name == in.Title })
			if i < 0 || len(in.Lines) == 0 {
				return refuse("pick what is claimed and for whom")
			}
			a := settings.Allowances[i]
			if a.Basis == "rate" && a.Rate <= 0 {
				return refuse("HR has not set a rate for %s yet", a.Name)
			}
			if from.After(today) || !to.Equal(from) {
				return refuse("an allowance is claimed for one day that has passed")
			}
			multiplier := settings.OvertimeMultiplier
			if working, err := s.IsWorkingDay(ctx, from); err != nil {
				return err
			} else if !working {
				multiplier = settings.RestDayMultiplier
			}
			taxable = a.Taxed
			details = map[string]any{"basis": a.Basis, "unit": a.Unit, "rate": a.Rate}
			if a.Basis == "overtime" {
				details["rate"] = multiplier
			}
			seen := map[string]bool{}
			for _, l := range in.Lines {
				if l.Quantity <= 0 || (l.EmployeeNo == "") == (l.CasualID == nil) {
					return refuse("everybody picked needs a quantity above zero")
				}
				if a.Basis == "overtime" && l.Quantity > 12 {
					return refuse("overtime cannot be more than 12 hours in a day")
				}
				next := line{quantity: l.Quantity, casual: l.CasualID}
				name, hourly := "", 0.0
				if l.CasualID != nil {
					if !d.HR && len(d.Team) == 0 {
						return ErrForbidden
					}
					// A manager claims for casual workers in their own department
					// or their team's; HR for anybody.
					if !d.HR {
						var ours bool
						var who string
						if err := tx.QueryRow(ctx, `SELECT c.name, c.department_id IS NOT NULL AND c.department_id IN
							(SELECT department_id FROM erp_employees WHERE employee_no = ANY($2) AND department_id IS NOT NULL)
							FROM erp_casual_workers c WHERE c.id = $1`, l.CasualID, append([]string{d.EmployeeNo}, d.Team...)).Scan(&who, &ours); err != nil {
							if errors.Is(err, pgx.ErrNoRows) {
								return ErrBadInput
							}
							return err
						}
						if !ours {
							return refuse("%s works for another department: their own manager or HR claims for them", who)
						}
					}
					if err := tx.QueryRow(ctx, `SELECT name, daily_rate / 8 FROM erp_casual_workers
						WHERE id = $1 AND status = 'working' AND started_on <= $2`, l.CasualID, from).Scan(&name, &hourly); err != nil {
						if errors.Is(err, pgx.ErrNoRows) {
							return ErrBadInput
						}
						return err
					}
				} else {
					if l.EmployeeNo != owner && !d.HR && !d.leads(l.EmployeeNo) {
						return ErrForbidden
					}
					on, err := findStaffer(ctx, tx, l.EmployeeNo)
					if err != nil {
						return err
					}
					if suspended, err := suspendedOn(ctx, tx, *on.id, from, from); err != nil {
						return err
					} else if suspended {
						return refuse("%s was suspended on %s", on.name, dayText(from))
					}
					next.employee, name = on.id, on.name
					if a.Basis == "overtime" {
						pay, err := s.CurrentCompensation(ctx, l.EmployeeNo, from)
						if errors.Is(err, ErrNoCompensation) {
							return refuse("%s has no salary on record, so overtime cannot be worked out", on.name)
						}
						if err != nil {
							return err
						}
						hourly = pay.MonthlyGross / hoursPerMonth
					}
				}
				if a.Basis == "overtime" && hourly <= 0 {
					return refuse("%s has no daily rate, so overtime cannot be worked out", name)
				}
				if seen[name+l.EmployeeNo] {
					return refuse("%s is on the claim twice", name)
				}
				seen[name+l.EmployeeNo] = true
				switch a.Basis {
				case "rate":
					next.amount = math.Round(a.Rate * l.Quantity)
				case "actual":
					next.amount = math.Round(l.Quantity)
				default:
					next.amount = math.Round(hourly * l.Quantity * multiplier)
				}
				// Money spent can be claimed twice in a day; a day's allowance cannot.
				if a.Basis != "actual" {
					var other string
					err := tx.QueryRow(ctx, `SELECT r.request_no FROM erp_staff_requests r
						JOIN erp_staff_request_lines x ON x.request_id = r.id
						WHERE r.kind = 'allowance' AND r.title = $1 AND r.starts_on = $2
						  AND r.stage NOT IN ('declined', 'withdrawn')
						  AND (x.employee_id = $3 OR x.casual_id = $4) LIMIT 1`, a.Name, from, next.employee, next.casual).Scan(&other)
					if err == nil {
						return refuse("%s already has %s for %s in %s", name, strings.ToLower(a.Name), dayText(from), other)
					}
					if !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
				}
				amount += next.amount
				lines = append(lines, next)
			}

		case "expense":
			amount = math.Round(in.Amount)
			if amount <= 0 {
				return refuse("enter an amount above zero")
			}
			if in.Receipt == nil {
				return refuse("attach the receipt")
			}
		case "advance", "loan":
			amount = math.Round(in.Amount)
			if amount <= 0 {
				return refuse("enter an amount above zero")
			}
			months := 1
			if in.Kind == "loan" {
				months = in.Months
				if months < 1 || months > 60 {
					return refuse("choose how many months to repay over")
				}
			} else if pay, err := s.CurrentCompensation(ctx, owner, today); err == nil && amount > pay.MonthlyGross/2 {
				return refuse("an advance can be up to half of a month's pay")
			} else if err != nil && !errors.Is(err, ErrNoCompensation) {
				return err
			}
			if amount < float64(months) {
				return ErrBadInput
			}
			details["months"], details["monthly"] = months, math.Ceil(amount/float64(months))
		case "letter":
			details["show_pay"] = in.ShowPay
		}

		stage := firstDesk(in.Kind, p)
		ref, err := nextRef(ctx, tx, prefix)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(details)
		if err := tx.QueryRow(ctx, `
			INSERT INTO erp_staff_requests (request_no, kind, employee_id, title, note, starts_on, ends_on, amount, taxable, details, stage)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
			ref, in.Kind, p.id, in.Title, in.Note, from, to, amount, taxable, raw, stage).Scan(&id); err != nil {
			return err
		}
		for _, l := range lines {
			if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_request_lines (request_id, employee_id, casual_id, quantity, amount)
				VALUES ($1, $2, $3, $4, $5)`, id, l.employee, l.casual, l.quantity, l.amount); err != nil {
				return err
			}
		}
		if in.Receipt != nil {
			file, err := saveRequestFile(ctx, tx, id, "receipt", in.Receipt, d.EmployeeNo)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE erp_staff_requests SET receipt_id = $2 WHERE id = $1`, id, file); err != nil {
				return err
			}
		}
		return s.requestMoved(ctx, tx, id, "asked", "", stage, "", d.EmployeeNo)
	})
	if err != nil {
		return nil, err
	}
	return s.GetStaffRequest(ctx, id, d)
}

// firstDesk is who sees a request first. Without a manager to ask, HR does.
// Loans and advances go department head, HR, and Finance above a set amount;
// spending goes manager, Finance, and the director above a set amount.
func firstDesk(kind string, p *staffer) string {
	if kind == "letter" || !p.managerOK {
		return stageHR
	}
	return stageManager
}

func nextDesk(r *StaffRequest, settings HRSettings) string {
	amount := *r.Amount
	if r.Kind == "letter" {
		return stageApproved
	}
	if r.Kind == "advance" || r.Kind == "loan" {
		switch {
		case r.Stage == stageManager:
			return stageHR
		case r.Stage == stageHR && amount > settings.FinanceLoanAbove:
			return stageFinance
		}
		return stageApproved
	}
	switch {
	case r.Stage == stageManager || r.Stage == stageHR:
		return stageFinance
	case r.Stage == stageFinance && amount > settings.DirectorAbove:
		return stageDirector
	}
	return stageToPay
}

// tripClashes refuses a trip on top of something else, or before the last one
// was accounted for.
func (s *Store) tripClashes(ctx context.Context, tx pgx.Tx, p *staffer, from, to time.Time, settings HRSettings) error {
	if suspended, err := suspendedOn(ctx, tx, *p.id, from, to); err != nil {
		return err
	} else if suspended {
		return refuse("%s is suspended during those dates", p.name)
	}
	var a, b time.Time
	err := tx.QueryRow(ctx, `SELECT starts_on, ends_on FROM erp_leave_requests WHERE employee_id = $1 AND status = 'approved'
		AND starts_on <= $3 AND ends_on >= $2 LIMIT 1`, p.id, from, to).Scan(&a, &b)
	if err == nil {
		return refuse("%s is on leave from %s to %s", p.name, dayText(a), dayText(b))
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var ref, place string
	err = tx.QueryRow(ctx, `SELECT request_no, title FROM erp_staff_requests WHERE employee_id = $1 AND kind = 'trip'
		AND stage NOT IN ('declined', 'withdrawn', 'closed') AND starts_on <= $3 AND ends_on >= $2 LIMIT 1`,
		p.id, from, to).Scan(&ref, &place)
	if err == nil {
		return refuse("this overlaps %s to %s", ref, place)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT request_no, title, ends_on FROM erp_staff_requests
		WHERE employee_id = $1 AND kind = 'trip' AND stage = 'paid' AND ends_on < $2`, p.id, todayHR())
	if err != nil {
		return err
	}
	type trip struct {
		ref, place string
		end        time.Time
	}
	open, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (trip, error) {
		var t trip
		return t, row.Scan(&t.ref, &t.place, &t.end)
	})
	if err != nil {
		return err
	}
	for _, t := range open {
		due, err := s.addWorkingDays(ctx, t.end, settings.AccountDays)
		if err != nil {
			return err
		}
		if due.Before(todayHR()) {
			return refuse("%s to %s has not been accounted for; finish that first", t.ref, t.place)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Deciding
// ---------------------------------------------------------------------------

// requestMoved writes the trail, and tells whoever it now waits for.
func (s *Store) requestMoved(ctx context.Context, tx pgx.Tx, id uuid.UUID, action, from, to, note, actor string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_request_events (request_id, action, from_stage, to_stage, note, actor_employee_no)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, action, from, to, note, actor); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE erp_staff_requests SET stage = $2, updated_at = NOW() WHERE id = $1`, id, to); err != nil {
		return err
	}
	if s.StaffPaymentsInFinance() {
		if err := s.handOver(ctx, tx, id, action, to); err != nil {
			return err
		}
	}
	var ref, kind, name string
	var owner uuid.UUID
	var manager *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT r.request_no, r.kind, TRIM(e.first_name || ' ' || e.last_name), e.id, e.manager_id
		FROM erp_staff_requests r JOIN erp_employees e ON e.id = r.employee_id WHERE r.id = $1`, id).
		Scan(&ref, &kind, &name, &owner, &manager); err != nil {
		return err
	}
	link := "/requests?id=" + ref
	if kind == "trip" || kind == "allowance" {
		link = "/allowances?id=" + ref
	}
	// Only a manager is one known person. The other desks see their queue.
	if to == stageManager {
		return notice(ctx, tx, manager, name+" is waiting for your decision on "+ref, link)
	}
	say := map[string]string{
		stageApproved: " was approved", stageToPay: s.readyToPayNote(), stagePaid: " has been paid",
		stageDeclined: " was declined: " + note, stageClosed: " is closed",
	}[to]
	if action == "accounts_returned" {
		say = ": the accounts came back to you: " + note
	}
	if say == "" || action == "withdrawn" {
		return nil
	}
	return notice(ctx, tx, &owner, ref+say, link)
}

// readyToPayNote is what the person hears when every desk has approved.
func (s *Store) readyToPayNote() string {
	if s.StaffPaymentsInFinance() {
		return " was approved and has gone to Finance to pay"
	}
	return " was approved and is ready to pay"
}

// DecideStaffRequest approves or declines at the desk the request is at. For a
// trip's accounts, declining sends them back to the traveller.
func (s *Store) DecideStaffRequest(ctx context.Context, id uuid.UUID, approve bool, note string, d Desk) (*StaffRequest, error) {
	note = strings.TrimSpace(note)
	if !approve && note == "" {
		return nil, refuse("say why, so the person knows")
	}
	settings, err := s.HRSettings(ctx)
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		r, err := s.loadRequest(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !r.canRead(d) {
			return ErrNotFound
		}
		if !r.decidableBy(d) {
			if r.gains(d.EmployeeNo) {
				return refuse("somebody else has to decide your own request")
			}
			return refuse("this is not waiting for you")
		}
		if r.Stage == stageAccounts {
			if !approve {
				return s.requestMoved(ctx, tx, id, "accounts_returned", r.Stage, stagePaid, note, d.EmployeeNo)
			}
			return s.acceptAccounts(ctx, tx, r, d)
		}
		if !approve {
			return s.requestMoved(ctx, tx, id, "declined", r.Stage, stageDeclined, note, d.EmployeeNo)
		}
		to := nextDesk(r, settings)
		if to == stageApproved && r.Kind != "letter" {
			if err := grantLoan(ctx, tx, r, d, r.Kind, *r.Amount, r.Details["monthly"], r.Note); err != nil {
				return err
			}
		}
		return s.requestMoved(ctx, tx, id, "approved", r.Stage, to, note, d.EmployeeNo)
	})
	if err != nil {
		return nil, err
	}
	return s.GetStaffRequest(ctx, id, d)
}

// grantLoan writes the approved loan where the Loans screen and the payroll
// preparation already read them, so the repayments come off salary.
func grantLoan(ctx context.Context, tx pgx.Tx, r *StaffRequest, d Desk, kind string, amount float64, monthly any, note string) error {
	asked, err := findStaffer(ctx, tx, r.EmployeeNo)
	if err != nil {
		return err
	}
	approver, err := findStaffer(ctx, tx, d.EmployeeNo)
	if err != nil {
		return err
	}
	loanType := "Salary advance"
	switch kind {
	case "loan":
		loanType = "Staff loan"
	case "recovery":
		loanType = "Travel money recovery"
	}
	today := todayHR()
	// The first of next month, so a month already being paid is left alone.
	start := time.Date(today.Year(), today.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	data, err := json.Marshal(map[string]any{
		"_entity": "loans", "reference": r.RequestNo, "employee": asked.name, "employeeNo": asked.no,
		"loanType": loanType, "amount": amount, "monthlyDeduction": monthly,
		"startDate": start.Format(dayLayout), "balance": amount, "currency": "UGX", "status": "Approved", "notes": note,
		"requestedBy": asked.name, "approvedBy": approver.name, "approvedAt": time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO erp_hr_module_records (module, status, data) VALUES ('payroll', 'Approved', $1)`, data)
	return err
}

func (s *Store) WithdrawStaffRequest(ctx context.Context, id uuid.UUID, d Desk) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		r, err := s.loadRequest(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if r.EmployeeNo != d.EmployeeNo && !(d.HR && r.canRead(d)) {
			return ErrNotFound
		}
		if !slices.Contains([]string{stageManager, stageHR, stageFinance, stageDirector}, r.Stage) {
			return refuse("%s has already been decided", r.RequestNo)
		}
		return s.requestMoved(ctx, tx, id, "withdrawn", r.Stage, stageWithdrew, "", d.EmployeeNo)
	})
}

// ---------------------------------------------------------------------------
// Paying
// ---------------------------------------------------------------------------

var payMethods = []string{"mobile_money", "bank_transfer", "petty_cash"}

// PayStaffRequests records one payment for everything picked. It records that
// money went out; it does not send any.
func (s *Store) PayStaffRequests(ctx context.Context, ids []uuid.UUID, method string, d Desk) (json.RawMessage, error) {
	if !d.Finance || d.EmployeeNo == "" {
		return nil, ErrForbidden
	}
	if s.StaffPaymentsInFinance() {
		return nil, errPaidInFinance()
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	ids = slices.Compact(ids)
	if len(ids) == 0 || len(ids) > 200 || !slices.Contains(payMethods, method) {
		return nil, ErrBadInput
	}
	var voucher uuid.UUID
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		if voucher, err = newVoucher(ctx, tx, method, d.EmployeeNo); err != nil {
			return err
		}
		for _, id := range ids {
			r, err := s.loadRequest(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if r.Stage != stageToPay {
				return refuse("%s is not ready to pay", r.RequestNo)
			}
			if r.gains(d.EmployeeNo) {
				return refuse("%s pays you, so somebody else in Finance has to pay it", r.RequestNo)
			}
			if slices.Contains(r.approvers, d.EmployeeNo) {
				return refuse("you approved %s, so somebody else in Finance has to pay it", r.RequestNo)
			}
			if _, err := tx.Exec(ctx, `UPDATE erp_staff_requests SET voucher_id = $2, paid_on = $3 WHERE id = $1`, id, voucher, todayHR()); err != nil {
				return err
			}
			if err := s.requestMoved(ctx, tx, id, "paid", r.Stage, stagePaid, "", d.EmployeeNo); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE erp_payment_vouchers SET total =
			(SELECT COALESCE(SUM(amount), 0) FROM erp_staff_requests WHERE voucher_id = $1) WHERE id = $1`, voucher)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetVoucher(ctx, voucher, d.Pay)
}

func newVoucher(ctx context.Context, tx pgx.Tx, method, actor string) (uuid.UUID, error) {
	var id uuid.UUID
	ref, err := nextRef(ctx, tx, "PV")
	if err != nil {
		return id, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO erp_payment_vouchers (voucher_no, method, paid_on, paid_by_employee_no)
		VALUES ($1, $2, $3, $4) RETURNING id`, ref, method, todayHR(), actor).Scan(&id)
	return id, err
}

const voucherSelect = `SELECT v.id, v.voucher_no, v.method, v.paid_on, v.total,
	COALESCE(TRIM(e.first_name || ' ' || e.last_name), '') AS paid_by
	FROM erp_payment_vouchers v LEFT JOIN erp_employees e ON e.employee_no = v.paid_by_employee_no`

// ListVouchers: a total holding overtime is shown only with the pay grant.
func (s *Store) ListVouchers(ctx context.Context, pay bool) (json.RawMessage, error) {
	return jsonRows(ctx, s.pool, `SELECT x.id, x.voucher_no, x.method, x.paid_on, x.paid_by,
		CASE WHEN $1 OR NOT EXISTS (SELECT 1 FROM erp_staff_requests o
		  WHERE o.voucher_id = x.id AND o.details->>'basis' = 'overtime') THEN x.total END AS total
		FROM (`+voucherSelect+` ORDER BY v.created_at DESC LIMIT 200) x`, pay)
}

// GetVoucher is the voucher with a line per person and request, and where each
// is paid: what a payment file is made of.
// GetVoucher: overtime amounts give a salary away, so without the pay grant
// they and the voucher's total come back empty.
func (s *Store) GetVoucher(ctx context.Context, id uuid.UUID, pay bool) (json.RawMessage, error) {
	return jsonRow(ctx, s.pool, `SELECT x.id, x.voucher_no, x.method, x.paid_on, x.paid_by,
		CASE WHEN $2 OR NOT EXISTS (SELECT 1 FROM erp_staff_requests o
		  WHERE o.voucher_id = x.id AND o.details->>'basis' = 'overtime') THEN x.total END AS total,
		(SELECT COALESCE(json_agg(p ORDER BY p.reference, p.name), '[]') FROM (
		SELECT r.request_no AS reference, r.kind, r.title, COALESCE(TRIM(le.first_name || ' ' || le.last_name), cw.name) AS name,
		       CASE WHEN $2 OR COALESCE(r.details->>'basis', '') <> 'overtime' THEN COALESCE(l.amount, r.amount) END AS amount, r.taxable,
		       COALESCE(le.attrs->>'mobileMoney', cw.mobile_money, '') AS mobile_money, COALESCE(le.phone, cw.phone, '') AS phone,
		       COALESCE(le.attrs->>'bankAccount', '') AS bank, COALESCE(le.attrs->>'accountNumber', '') AS account
		FROM erp_staff_requests r
		LEFT JOIN erp_staff_request_lines l ON l.request_id = r.id
		LEFT JOIN erp_casual_workers cw ON cw.id = l.casual_id
		LEFT JOIN erp_employees le ON le.id = CASE WHEN l.id IS NULL THEN r.employee_id ELSE l.employee_id END
		WHERE r.voucher_id = x.id
		UNION ALL
		SELECT cw.worker_no, 'wages', 'Casual wages', cw.name, SUM(cd.amount), false, cw.mobile_money, cw.phone, '', ''
		FROM erp_casual_days cd JOIN erp_casual_workers cw ON cw.id = cd.casual_id WHERE cd.voucher_id = x.id
		GROUP BY cw.id) p) AS lines
		FROM (`+voucherSelect+` WHERE v.id = $1) x`, id, pay)
}

// ---------------------------------------------------------------------------
// Accounting for a trip
// ---------------------------------------------------------------------------

type TripAccountsInput struct {
	Spent    float64    `json:"spent"`
	Returned bool       `json:"returned"`
	Report   string     `json:"report"`
	Receipt  *FileInput `json:"receipt"`
}

// AccountForTrip says what the travel money went on. The per diem needs no
// receipts.
func (s *Store) AccountForTrip(ctx context.Context, id uuid.UUID, in TripAccountsInput, d Desk) (*StaffRequest, error) {
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		r, err := s.loadRequest(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if d.EmployeeNo == "" || (r.EmployeeNo != d.EmployeeNo && !(d.HR && r.canRead(d))) {
			return ErrNotFound
		}
		if r.Kind != "trip" || r.Stage != stagePaid {
			return refuse("%s is not waiting for accounts", r.RequestNo)
		}
		if r.EndsOn >= todayHR().Format(dayLayout) {
			return refuse("account for the trip once it is over")
		}
		in.Report = strings.TrimSpace(in.Report)
		if in.Spent < 0 || in.Report == "" {
			return refuse("write a short trip report")
		}
		if in.Receipt == nil && in.Spent > 0 && !r.HasReceipt {
			return refuse("attach the receipts")
		}
		given, _ := r.Details["travel"].(float64)
		raw, err := json.Marshal(TripAccounts{Given: given, Spent: math.Round(in.Spent), Returned: in.Returned && in.Spent < given,
			Report: in.Report, FiledOn: todayHR().Format(dayLayout)})
		if err != nil {
			return err
		}
		var file *uuid.UUID
		if in.Receipt != nil {
			if file, err = saveRequestFile(ctx, tx, id, "accounts", in.Receipt, d.EmployeeNo); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_staff_requests SET accounts = $2, receipt_id = COALESCE($3, receipt_id) WHERE id = $1`,
			id, raw, file); err != nil {
			return err
		}
		return s.requestMoved(ctx, tx, id, "accounted", r.Stage, stageAccounts, "", d.EmployeeNo)
	})
	if err != nil {
		return nil, err
	}
	return s.GetStaffRequest(ctx, id, d)
}

// acceptAccounts settles the difference: money kept comes off salary, money the
// traveller added is paid back.
func (s *Store) acceptAccounts(ctx context.Context, tx pgx.Tx, r *StaffRequest, d Desk) error {
	if r.Accounts == nil {
		return ErrConflict
	}
	left := r.Accounts.Given - r.Accounts.Spent
	if left > 0 && !r.Accounts.Returned {
		if err := grantLoan(ctx, tx, r, d, "recovery", left, left, "Travel money not spent on "+r.RequestNo); err != nil {
			return err
		}
	}
	if left < 0 {
		settings, err := s.HRSettings(ctx)
		if err != nil {
			return err
		}
		// Finance accepting the accounts is the Finance step; above the limit
		// the extra cost still goes to the director, like any expense.
		stage := stageToPay
		if -left > settings.DirectorAbove {
			stage = stageDirector
		}
		ref, err := nextRef(ctx, tx, requestPrefixes["expense"])
		if err != nil {
			return err
		}
		var id uuid.UUID
		today := todayHR()
		if err := tx.QueryRow(ctx, `INSERT INTO erp_staff_requests (request_no, kind, employee_id, title, note, amount, stage, receipt_id, starts_on, ends_on)
			SELECT $2, 'expense', employee_id, 'Extra travel cost', 'Extra cost on ' || request_no, $3, $4, receipt_id, $5, $5
			FROM erp_staff_requests WHERE id = $1 RETURNING id`, r.ID, ref, -left, stage, today).Scan(&id); err != nil {
			return err
		}
		if err := s.requestMoved(ctx, tx, id, "approved", "", stage, "Accepted with the accounts of "+r.RequestNo, d.EmployeeNo); err != nil {
			return err
		}
	}
	return s.requestMoved(ctx, tx, r.ID, "accounts_accepted", r.Stage, stageClosed, "", d.EmployeeNo)
}

// RecoverTrip takes the travel money of a trip nobody accounted for off salary.
func (s *Store) RecoverTrip(ctx context.Context, id uuid.UUID, d Desk) (*StaffRequest, error) {
	settings, err := s.HRSettings(ctx)
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		r, err := s.loadRequest(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !d.Finance || d.EmployeeNo == "" || r.gains(d.EmployeeNo) {
			return ErrForbidden
		}
		if err := s.setAccountsDue(ctx, r, settings); err != nil {
			return err
		}
		if r.AccountsDue == "" || r.AccountsDue >= todayHR().Format(dayLayout) {
			return refuse("the accounts of %s are not overdue", r.RequestNo)
		}
		// Only travel money is taken back; the per diem was theirs to spend.
		given, _ := r.Details["travel"].(float64)
		if given <= 0 {
			return refuse("%s gave no travel money, so there is nothing to take back", r.RequestNo)
		}
		if err := grantLoan(ctx, tx, r, d, "recovery", given, given, r.RequestNo+" not accounted for"); err != nil {
			return err
		}
		return s.requestMoved(ctx, tx, id, "recovered", r.Stage, stageClosed, "Taken off salary", d.EmployeeNo)
	})
	if err != nil {
		return nil, err
	}
	return s.GetStaffRequest(ctx, id, d)
}

// ---------------------------------------------------------------------------
// Receipts
// ---------------------------------------------------------------------------

// requestFiles marks files sent with a request. Who may read one is who may
// read the request, not who holds the HR-records grant.
const requestFiles = "staff-requests"

func saveRequestFile(ctx context.Context, q querier, id uuid.UUID, entity string, f *FileInput, by string) (*uuid.UUID, error) {
	saved, err := createAttachment(ctx, q, CreateAttachmentInput{OwnerModule: requestFiles, OwnerEntity: entity,
		OwnerRecordID: id.String(), Filename: f.Name, MIME: f.MIME, Content: f.Content, UploadedBy: by})
	if err != nil {
		return nil, err
	}
	return &saved.ID, nil
}

func (s *Store) StaffRequestReceipt(ctx context.Context, id uuid.UUID, d Desk) (*AttachmentContent, error) {
	r, err := s.loadRequest(ctx, s.pool, id, false)
	if err != nil {
		return nil, err
	}
	if !r.canRead(d) || r.receiptID == nil {
		return nil, ErrNotFound
	}
	return s.GetAttachment(ctx, *r.receiptID)
}

// ReassignStaffRequest is HR handing a request that waits on a manager to
// somebody else, or to HR itself when employeeNo is empty.
func (s *Store) ReassignStaffRequest(ctx context.Context, id uuid.UUID, employeeNo, note string, d Desk) (*StaffRequest, error) {
	if !d.HR || d.EmployeeNo == "" {
		return nil, ErrForbidden
	}
	note = strings.Join(strings.Fields(note), " ")
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		r, err := s.loadRequest(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if r.Stage != stageManager {
			return refuse("only a request waiting on a manager can be handed to somebody else")
		}
		if employeeNo == "" {
			return s.requestMoved(ctx, tx, id, "reassigned", r.Stage, stageHR, strings.TrimSpace("Sent to HR. "+note), d.EmployeeNo)
		}
		to, err := findStaffer(ctx, tx, employeeNo)
		if err != nil {
			return err
		}
		if to.status == "terminated" {
			return refuse("%s has left", to.name)
		}
		if r.gains(to.no) || r.filedBy == to.no {
			return refuse("%s cannot decide a request they gain from or filed", to.name)
		}
		if _, err := tx.Exec(ctx, `UPDATE erp_staff_requests SET assigned_to_employee_no = $2, updated_at = NOW() WHERE id = $1`, id, to.no); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO erp_staff_request_events (request_id, action, from_stage, to_stage, note, actor_employee_no)
			VALUES ($1, 'reassigned', $2, $2, $3, $4)`, id, r.Stage, strings.TrimSpace("Handed to "+to.name+". "+note), d.EmployeeNo); err != nil {
			return err
		}
		return notice(ctx, tx, to.id, r.RequestNo+" from "+r.EmployeeName+" is waiting for your decision", "/requests?id="+r.RequestNo)
	})
	if err != nil {
		return nil, err
	}
	return s.GetStaffRequest(ctx, id, d)
}
