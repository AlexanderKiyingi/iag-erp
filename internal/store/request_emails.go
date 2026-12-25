package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Request emails: when someone raises or moves a leave request or a payroll
// run, the HR app works out who should hear about it and writes the message.
// It used to send that itself over SMTP, which production never had, so every
// one of them failed without a word. Now it hands the message here and this
// service passes it to the notifications service, as it does its own emails.
//
// The app chooses the words and the people, so this service checks both: the
// record has to exist, and every address has to belong to the company — a
// staff member's own address, or one at a domain staff addresses use. A public
// mail domain (gmail.com and the like) never counts as the company's, so an
// address there goes only when it is a staff member's own.

const (
	RequestEmailMaxRecipients = 50
	RequestEmailMaxSubject    = 300
	RequestEmailMaxText       = 20000
)

// RequestEmailEntities are the records the HR app sends request emails about.
var RequestEmailEntities = map[string]bool{"leave-requests": true, "payroll-runs": true}

// requestEmailEvents are the moments the app emails about. "rejected" and
// "paid" tell people how it ended; the rest put it on somebody's desk.
var requestEmailEvents = map[string]string{
	"created":   "approval.pending",
	"submitted": "approval.pending",
	"advanced":  "approval.pending",
	"amended":   "approval.pending",
	"commented": "approval.pending",
	"rejected":  "approval.decision",
	"paid":      "approval.decision",
}

var publicMailDomains = map[string]bool{
	"gmail.com": true, "googlemail.com": true, "yahoo.com": true, "yahoo.co.uk": true,
	"ymail.com": true, "outlook.com": true, "hotmail.com": true, "live.com": true,
	"msn.com": true, "icloud.com": true, "me.com": true, "mac.com": true, "aol.com": true,
	"proton.me": true, "protonmail.com": true, "gmx.com": true, "mail.com": true,
	"zoho.com": true, "yandex.com": true,
}

type RequestEmailInput struct {
	Entity     string   `json:"entity"`
	RecordID   string   `json:"record_id"`
	Event      string   `json:"event"`
	Recipients []string `json:"recipients"`
	Subject    string   `json:"subject"`
	Text       string   `json:"text"`
	// Href links to the record in the HR app. It is kept only when it starts
	// with the app's own address (appURL), so a message cannot carry a link
	// somewhere else under the company's name.
	Href string `json:"href"`
}

type RequestEmailResult struct {
	Queued int `json:"queued"`
	// Refused are the addresses that are not the company's.
	Refused []string `json:"refused"`
	// Failed could not be handed to the notifications service.
	Failed int `json:"failed"`
}

// SendRequestEmails checks a request email and hands one message per
// recipient to mailer. ErrBadInput when the message is malformed, ErrNotFound
// when the record does not exist, ErrConflict (with the reason) when none of
// the addresses is the company's.
func (s *Store) SendRequestEmails(ctx context.Context, mailer Mailer, appURL string, in RequestEmailInput) (RequestEmailResult, error) {
	res := RequestEmailResult{Refused: []string{}}
	clean, err := cleanRequestEmail(in, appURL)
	if err != nil {
		return res, err
	}
	id, _ := uuid.Parse(clean.RecordID)
	switch clean.Entity {
	case "leave-requests":
		_, err = s.GetLeaveRequest(ctx, id)
	case "payroll-runs":
		_, err = s.GetPayrollRun(ctx, id)
	}
	if err != nil {
		return res, err
	}

	staff, err := s.staffEmails(ctx)
	if err != nil {
		return res, err
	}
	allowed, refused := splitCompanyAddresses(clean.Recipients, staff)
	res.Refused = refused
	if len(allowed) == 0 {
		return res, fmt.Errorf("%w: none of these addresses belongs to a member of staff or the company's mail domain", ErrConflict)
	}

	template := requestEmailEvents[clean.Event]
	vars := map[string]string{"Title": clean.Subject, "Body": clean.Text}
	if clean.Href != "" {
		vars["Href"] = clean.Href
	}
	// The same message to the same person is one email however often the app
	// retries: the notifications service drops a repeated event id.
	sum := sha256.Sum256([]byte(clean.Subject + "\n" + clean.Text))
	base := "erp.request-email:" + clean.Entity + ":" + clean.RecordID + ":" + clean.Event + ":" + hex.EncodeToString(sum[:6]) + ":"
	for _, to := range allowed {
		if err := mailer.PublishEmail(ctx, base+to, to, template, vars); err != nil {
			res.Failed++
			continue
		}
		res.Queued++
	}
	return res, nil
}

// cleanRequestEmail trims and checks the message. Recipients come back
// lower-cased, without duplicates, in the order given.
func cleanRequestEmail(in RequestEmailInput, appURL string) (RequestEmailInput, error) {
	out := RequestEmailInput{
		Entity:   strings.TrimSpace(in.Entity),
		RecordID: strings.TrimSpace(in.RecordID),
		Event:    strings.ToLower(strings.TrimSpace(in.Event)),
		Subject:  strings.TrimSpace(in.Subject),
		Text:     strings.TrimSpace(in.Text),
	}
	if !RequestEmailEntities[out.Entity] {
		return out, ErrBadInput
	}
	if _, err := uuid.Parse(out.RecordID); err != nil {
		return out, ErrBadInput
	}
	if _, ok := requestEmailEvents[out.Event]; !ok {
		return out, ErrBadInput
	}
	if out.Subject == "" || out.Text == "" ||
		utf8.RuneCountInString(out.Subject) > RequestEmailMaxSubject ||
		utf8.RuneCountInString(out.Text) > RequestEmailMaxText ||
		strings.ContainsAny(out.Subject, "\r\n") {
		return out, ErrBadInput
	}
	seen := map[string]bool{}
	for _, raw := range in.Recipients {
		addr := strings.ToLower(strings.TrimSpace(raw))
		if addr == "" || seen[addr] {
			continue
		}
		parsed, err := mail.ParseAddress(addr)
		if err != nil || parsed.Address != addr || parsed.Name != "" {
			return out, ErrBadInput
		}
		seen[addr] = true
		out.Recipients = append(out.Recipients, addr)
	}
	if len(out.Recipients) == 0 || len(out.Recipients) > RequestEmailMaxRecipients {
		return out, ErrBadInput
	}
	if href := strings.TrimSpace(in.Href); href != "" && appURL != "" &&
		(href == appURL || strings.HasPrefix(href, appURL+"/")) && !strings.ContainsAny(href, " \r\n") {
		out.Href = href
	}
	return out, nil
}

// splitCompanyAddresses keeps a staff member's own address, and any address at
// a non-public domain that some staff address uses.
func splitCompanyAddresses(recipients []string, staff map[string]bool) (allowed, refused []string) {
	domains := map[string]bool{}
	for addr := range staff {
		if d := emailDomain(addr); d != "" && !publicMailDomains[d] {
			domains[d] = true
		}
	}
	refused = []string{}
	for _, addr := range recipients {
		if staff[addr] || domains[emailDomain(addr)] {
			allowed = append(allowed, addr)
		} else {
			refused = append(refused, addr)
		}
	}
	return allowed, refused
}

func emailDomain(addr string) string {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return ""
	}
	return addr[at+1:]
}

// staffEmails is every address on a staff record of someone who has not left,
// lower-cased.
func (s *Store) staffEmails(ctx context.Context) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT lower(btrim(email)) FROM erp_employees
		WHERE email IS NOT NULL AND btrim(email) <> '' AND status <> 'terminated'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, err
		}
		out[e] = true
	}
	return out, rows.Err()
}
