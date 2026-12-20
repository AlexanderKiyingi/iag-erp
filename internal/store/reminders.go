package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"iag-erp/backend/internal/notify"
)

// Reminder emails HR sends by hand: a review waiting on someone, a policy not
// signed, papers missing from a staff file. One a day per person per subject,
// so pressing the button twice does not write to anybody twice.

// Mailer is the part of notify.Publisher that reminders need.
type Mailer interface {
	PublishEmail(ctx context.Context, eventID, recipient, templateID string, variables map[string]string) error
}

type ReminderResult struct {
	Sent int `json:"sent"`
	// AlreadySent had this reminder today.
	AlreadySent int `json:"already_sent"`
	// NoEmail have no email address on their staff record.
	NoEmail int `json:"no_email"`
	// Failed could not be handed to the email service, and can be tried again.
	Failed int `json:"failed"`
}

type Reminder struct {
	kind      string
	subjectID uuid.UUID
	to        []reminderRecipient
}

type reminderRecipient struct {
	employeeID          uuid.UUID
	employeeNo          string
	firstName, email    string
	title, body, action string
}

// reminderSenders is how many go out at once. The broker client waits up to a
// second to fill a batch, so one at a time would take a second each.
const reminderSenders = 64

func (s *Store) SendReminder(ctx context.Context, mail Mailer, r Reminder, link, actorEmployeeNo string) (ReminderResult, error) {
	var out ReminderResult
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, reminderSenders)
	for _, to := range r.to {
		if strings.TrimSpace(to.email) == "" {
			out.NoEmail++
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func(to reminderRecipient) {
			defer func() { <-slots; wg.Done() }()
			sent, err := s.sendOneReminder(ctx, mail, r, to, link, actorEmployeeNo)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				out.Failed++
			case sent:
				out.Sent++
			default:
				out.AlreadySent++
			}
		}(to)
	}
	wg.Wait()
	return out, ctx.Err()
}

func (s *Store) sendOneReminder(ctx context.Context, mail Mailer, r Reminder, to reminderRecipient, link, actor string) (bool, error) {
	var logID uuid.UUID
	err := s.pool.QueryRow(ctx, `
		INSERT INTO erp_reminder_log (kind, subject_id, employee_id, sent_by_employee_no)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING RETURNING id`,
		r.kind, r.subjectID, to.employeeID, actor).Scan(&logID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	body := fmt.Sprintf("Hello %s,\n\n%s", to.firstName, to.body)
	if to.action != "" {
		body += "\n\n" + to.action
		if link != "" {
			body += ": " + link
		}
	}
	// The log row's id, so a retry after a failure is a new message.
	if err := mail.PublishEmail(ctx, "erp.reminder:"+logID.String(), strings.TrimSpace(to.email),
		notify.TemplateAlert, map[string]string{"Title": to.title, "Body": body}); err != nil {
		// Not sent, so it must not count as today's reminder. The request may be
		// what failed, so this does not depend on it.
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = s.pool.Exec(undo, `DELETE FROM erp_reminder_log WHERE id = $1`, logID)
		return false, err
	}
	return true, nil
}

func (s *Store) reminderPeople(ctx context.Context, where string, args ...any) ([]reminderRecipient, error) {
	rows, err := s.pool.Query(ctx, `SELECT e.id, e.employee_no, e.first_name, COALESCE(e.email, '')
		FROM erp_employees e WHERE `+workingStaff+` AND `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []reminderRecipient
	for rows.Next() {
		var to reminderRecipient
		if err := rows.Scan(&to.employeeID, &to.employeeNo, &to.firstName, &to.email); err != nil {
			return nil, err
		}
		out = append(out, to)
	}
	return out, rows.Err()
}

// ReviewReminder is for whoever a review is waiting on.
func (s *Store) ReviewReminder(ctx context.Context, id uuid.UUID) (Reminder, error) {
	r := Reminder{kind: "review", subjectID: id}
	review, err := s.GetReview(ctx, id)
	if err != nil {
		return r, err
	}
	var managerNo string
	if err := s.pool.QueryRow(ctx, `SELECT `+reviewManagerNo+` FROM erp_performance_reviews r
		JOIN erp_employees e ON e.id = r.employee_id WHERE r.id = $1`, id).Scan(&managerNo); err != nil {
		return r, err
	}
	signed := map[string]bool{}
	for _, g := range review.Signatures {
		signed[g.Party] = true
	}

	who, body, action := "", "", "Open the HR app"
	switch {
	case review.Status == "draft" || review.Status == "self_review":
		who, body = review.EmployeeNo, fmt.Sprintf("Your %s review is waiting for your self-review.", review.CycleCode)
	case review.Status == "manager_review" || review.Status == "calibration":
		who, body = managerNo, fmt.Sprintf("%s's %s review is waiting for you to finish it.", review.EmployeeName, review.CycleCode)
	case (review.Status == "shared" || review.Status == "acknowledged") && !signed[PartyManager]:
		who, body = managerNo, fmt.Sprintf("%s's %s review is waiting for your signature.", review.EmployeeName, review.CycleCode)
		action = "Sign it in My HR"
	case review.Status == "shared":
		who, body = review.EmployeeNo, fmt.Sprintf("Your %s review is ready for you to read and sign.", review.CycleCode)
		action = "Sign it in My HR"
	default:
		return r, fmt.Errorf("%w: this review is not waiting on the manager or the employee", ErrConflict)
	}
	if who == "" {
		return r, fmt.Errorf("%w: this review has no reviewer, and the person has no manager on file", ErrConflict)
	}
	r.to, err = s.reminderPeople(ctx, `e.employee_no = $1`, who)
	for i := range r.to {
		r.to[i].title, r.to[i].body, r.to[i].action = "Performance review: "+review.CycleCode, body, action
	}
	return r, err
}

// PolicyReminder is for everybody who has not signed the current revision.
func (s *Store) PolicyReminder(ctx context.Context, id uuid.UUID) (Reminder, error) {
	r := Reminder{kind: "policy", subjectID: id}
	p, err := s.GetPolicy(ctx, id)
	if err != nil {
		return r, err
	}
	if !p.Active {
		return r, fmt.Errorf("%w: this policy is no longer in use", ErrConflict)
	}
	r.to, err = s.reminderPeople(ctx, `NOT EXISTS (SELECT 1 FROM erp_policy_signatures g
		WHERE g.policy_id = $1 AND g.revision = $2 AND g.employee_id = e.id)`, id, p.Revision)
	for i := range r.to {
		r.to[i].title = "Please sign: " + p.Name
		r.to[i].body = fmt.Sprintf("Please read and sign the %s policy (version %s).", p.Name, p.Version)
		r.to[i].action = "Sign it in My HR"
	}
	return r, err
}

// DocumentReminder asks one person for what is missing from their staff file.
func (s *Store) DocumentReminder(ctx context.Context, employeeNo string, missing []string) (Reminder, error) {
	r := Reminder{kind: "documents"}
	var items []string
	for _, m := range missing {
		// These go into an email, one line each.
		m = strings.Join(strings.Fields(m), " ")
		if m == "" || len(m) > 80 {
			return r, ErrBadInput
		}
		items = append(items, "- "+m)
	}
	if len(items) == 0 || len(items) > 20 {
		return r, ErrBadInput
	}
	to, err := s.reminderPeople(ctx, `e.employee_no = $1`, employeeNo)
	if err != nil {
		return r, err
	}
	if len(to) == 0 {
		return r, ErrNotFound
	}
	to[0].title = "Missing from your staff file"
	to[0].body = "HR still needs the following from you:\n\n" + strings.Join(items, "\n") + "\n\nPlease give them to HR."
	r.to, r.subjectID = to, to[0].employeeID
	return r, nil
}
