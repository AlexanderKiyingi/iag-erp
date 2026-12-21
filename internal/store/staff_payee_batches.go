package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Batches of casual workers' payment details (decision 2026-12-22). A big
// seasonal roster is entered once for a site by a supervisor or an HR officer,
// as one batch (PYB-2026-0001) of many entries, and confirmed in one action by
// somebody who is neither the submitter nor anybody paid in it. The confirmer
// may send single entries back; the rest go through. Each entry is still an
// ordinary set of details with its own history.

const maxBatchEntries = 1000

// PayeeBatchEntryInput is one casual worker's details in a batch.
type PayeeBatchEntryInput struct {
	WorkerNo string `json:"worker_no"`
	PayeeAccountInput
}

// PayeeBatchInput is a list for one site.
type PayeeBatchInput struct {
	Site    string                 `json:"site"`
	Note    string                 `json:"note"`
	Entries []PayeeBatchEntryInput `json:"entries"`
}

// PayeeBatch is a batch as lists show it.
type PayeeBatch struct {
	ID              uuid.UUID `json:"id"`
	Ref             string    `json:"ref"`
	Site            string    `json:"site"`
	Note            string    `json:"note"`
	SubmittedBy     string    `json:"submitted_by"`
	SubmittedByName string    `json:"submitted_by_name"`
	SubmittedAt     time.Time `json:"submitted_at"`
	// Status is waiting while any entry waits, otherwise decided.
	Status    string `json:"status"`
	Entries   int    `json:"entries"`
	Waiting   int    `json:"waiting"`
	Confirmed int    `json:"confirmed"`
	Rejected  int    `json:"rejected"`
	Withdrawn int    `json:"withdrawn"`
}

// PayeeBatchDetail is a batch with its entries, numbers masked.
type PayeeBatchDetail struct {
	PayeeBatch
	Items []PayeeAccount `json:"items"`
}

// PayeeBatchReview is a batch for its confirmer: every waiting entry with the
// whole number.
type PayeeBatchReview struct {
	PayeeBatch
	Items []PayeeAccountFull `json:"items"`
}

// PayeeBatchRejection sends one entry back, with a reason.
type PayeeBatchRejection struct {
	ID   uuid.UUID `json:"id"`
	Note string    `json:"note"`
}

// PayeeBatchResult is what a decision did.
type PayeeBatchResult struct {
	PayeeBatch
	ConfirmedNow int `json:"confirmed_now"`
	RejectedNow  int `json:"rejected_now"`
}

const batchCols = `b.id, b.ref, b.site, b.note, b.submitted_by_employee_no, COALESCE(TRIM(s.first_name || ' ' || s.last_name), ''), b.submitted_at,
	COUNT(a.id)::int, COUNT(a.id) FILTER (WHERE a.status = 'pending')::int,
	COUNT(a.id) FILTER (WHERE a.status IN ('confirmed', 'superseded', 'retired'))::int,
	COUNT(a.id) FILTER (WHERE a.status = 'rejected')::int, COUNT(a.id) FILTER (WHERE a.status = 'withdrawn')::int`

const batchFrom = `FROM erp_staff_payee_batches b LEFT JOIN erp_employees s ON s.employee_no = b.submitted_by_employee_no
	LEFT JOIN erp_staff_payee_accounts a ON a.batch_id = b.id`

func scanBatch(row pgx.Row) (PayeeBatch, error) {
	var b PayeeBatch
	err := row.Scan(&b.ID, &b.Ref, &b.Site, &b.Note, &b.SubmittedBy, &b.SubmittedByName, &b.SubmittedAt,
		&b.Entries, &b.Waiting, &b.Confirmed, &b.Rejected, &b.Withdrawn)
	b.Status = "decided"
	if b.Waiting > 0 {
		b.Status = "waiting"
	}
	return b, err
}

func batchByID(ctx context.Context, q querier, id uuid.UUID) (PayeeBatch, error) {
	b, err := scanBatch(q.QueryRow(ctx, `SELECT `+batchCols+` `+batchFrom+` WHERE b.id = $1 GROUP BY b.id, s.id`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// newBatch opens a batch and gives it its number: PYB-2026-0001.
func newBatch(ctx context.Context, tx pgx.Tx, site, note, actorNo string) (uuid.UUID, string, error) {
	ref, err := nextRef(ctx, tx, fmt.Sprintf("PYB-%d", time.Now().Year()))
	if err != nil {
		return uuid.Nil, "", err
	}
	var id uuid.UUID
	err = tx.QueryRow(ctx, `INSERT INTO erp_staff_payee_batches (ref, site, note, submitted_by_employee_no) VALUES ($1, $2, $3, $4) RETURNING id`,
		ref, site, note, actorNo).Scan(&id)
	return id, ref, err
}

// SubmitPayeeBatch enters the details of many casual workers at one site,
// waiting for somebody else to confirm them. All or nothing: one entry that
// cannot be taken refuses the list, naming the worker, so nothing is half in.
func (s *Store) SubmitPayeeBatch(ctx context.Context, in PayeeBatchInput, actorNo string, scope PayeeScope) (PayeeBatchDetail, error) {
	if strings.TrimSpace(actorNo) == "" {
		return PayeeBatchDetail{}, ErrForbidden
	}
	if _, err := s.payeeKeyring(false); err != nil {
		return PayeeBatchDetail{}, err
	}
	in.Site, in.Note = strings.TrimSpace(in.Site), strings.TrimSpace(in.Note)
	if in.Site == "" {
		return PayeeBatchDetail{}, refuse("say which site this list is for")
	}
	if err := scope.allowsSite(in.Site); err != nil {
		return PayeeBatchDetail{}, err
	}
	if len(in.Entries) == 0 || len(in.Entries) > maxBatchEntries {
		return PayeeBatchDetail{}, refuse("a list has 1 to %d workers", maxBatchEntries)
	}
	cleaned := make([]PayeeAccountInput, len(in.Entries))
	seen := map[string]bool{}
	for i, e := range in.Entries {
		no := strings.TrimSpace(e.WorkerNo)
		if no == "" {
			return PayeeBatchDetail{}, refuse("entry %d has no worker number", i+1)
		}
		if seen[strings.ToUpper(no)] {
			return PayeeBatchDetail{}, refuse("%s is in the list twice", no)
		}
		seen[strings.ToUpper(no)] = true
		c, err := e.PayeeAccountInput.clean()
		if err != nil {
			return PayeeBatchDetail{}, forWorker(no, err)
		}
		cleaned[i] = c
	}
	var out PayeeBatchDetail
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		batchID, _, err := newBatch(ctx, tx, in.Site, in.Note, actorNo)
		if err != nil {
			return err
		}
		for i, e := range in.Entries {
			who, site, err := casualPayee(ctx, tx, e.WorkerNo)
			if err != nil {
				return forWorker(e.WorkerNo, err)
			}
			if site != "" && !strings.EqualFold(site, in.Site) {
				return refuse("%s works at %s, not %s", who.no, site, in.Site)
			}
			if err := scope.allows(who.no, site); err != nil {
				return err
			}
			if _, err := s.insertPayee(ctx, tx, who, cleaned[i], actorNo, &batchID, ""); err != nil {
				return forWorker(who.no, err)
			}
		}
		out, err = batchDetail(ctx, tx, batchID)
		return err
	})
	return out, err
}

// forWorker puts a worker's number in front of why one entry was refused.
func forWorker(no string, err error) error {
	no = strings.TrimSpace(no)
	switch {
	case errors.Is(err, ErrNotFound):
		return refuse("%s is not a casual worker here", no)
	case errors.Is(err, ErrConflict):
		return refuse("%s: %s", no, strings.TrimPrefix(err.Error(), "conflict: "))
	}
	return err
}

func batchEntries(ctx context.Context, q querier, id uuid.UUID, status string) ([]PayeeAccountFull, error) {
	rows, err := q.Query(ctx, `SELECT `+payeeCols+` `+payeeFrom+` WHERE a.batch_id = $1 AND ($2 = '' OR a.status = $2)
		ORDER BY COALESCE(e.employee_no, c.worker_no), a.ref`, id, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PayeeAccountFull
	for rows.Next() {
		f, err := scanPayee(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func batchDetail(ctx context.Context, q querier, id uuid.UUID) (PayeeBatchDetail, error) {
	b, err := batchByID(ctx, q, id)
	if err != nil {
		return PayeeBatchDetail{}, err
	}
	entries, err := batchEntries(ctx, q, id, "")
	if err != nil {
		return PayeeBatchDetail{}, err
	}
	d := PayeeBatchDetail{PayeeBatch: b, Items: []PayeeAccount{}}
	for _, e := range entries {
		d.Items = append(d.Items, e.PayeeAccount)
	}
	return d, nil
}

// PayeeBatchDetail is a batch with its entries, masked.
func (s *Store) PayeeBatchDetail(ctx context.Context, id uuid.UUID) (PayeeBatchDetail, error) {
	return batchDetail(ctx, s.pool, id)
}

// ListPayeeBatches lists batches, newest first; status is waiting, decided or
// all.
func (s *Store) ListPayeeBatches(ctx context.Context, status string) ([]PayeeBatch, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+batchCols+` `+batchFrom+` GROUP BY b.id, s.id ORDER BY b.submitted_at DESC, b.ref DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PayeeBatch{}
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, err
		}
		if status == "" || status == "all" || status == b.Status {
			out = append(out, b)
		}
	}
	return out, rows.Err()
}

// lockBatch locks the entries still waiting and refuses a confirmer who is
// the submitter, or one of the people paid.
func lockBatch(ctx context.Context, tx pgx.Tx, id uuid.UUID, actorNo string) ([]PayeeAccountFull, error) {
	if _, err := batchByID(ctx, tx, id); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT a.id FROM erp_staff_payee_accounts a WHERE a.batch_id = $1 AND a.status = 'pending' ORDER BY a.id FOR UPDATE`, id)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var x uuid.UUID
		if err := rows.Scan(&x); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, refuse("nothing in this list is waiting to be confirmed")
	}
	entries, err := batchEntries(ctx, tx, id, "pending")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if why := confirmerConflict(e.PayeeAccount, actorNo); why != "" {
			return nil, refuse("%s", why)
		}
	}
	return entries, nil
}

// ReviewPayeeBatch gives the confirmer every waiting entry with the whole
// number, to check against what the workers gave. Refused to the submitter and
// to anybody paid in the list; each look is recorded against each entry.
func (s *Store) ReviewPayeeBatch(ctx context.Context, id uuid.UUID, actorNo string) (PayeeBatchReview, error) {
	if strings.TrimSpace(actorNo) == "" {
		return PayeeBatchReview{}, ErrForbidden
	}
	var out PayeeBatchReview
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		entries, err := lockBatch(ctx, tx, id, actorNo)
		if err != nil {
			return err
		}
		for i := range entries {
			if err := s.withHolders(ctx, tx, &entries[i]); err != nil {
				return err
			}
			note := ""
			if entries[i].SharedNumber {
				note = "number also held by someone else"
			}
			if err := payeeEvent(ctx, tx, entries[i].ID, "reviewed", actorNo, note); err != nil {
				return err
			}
		}
		b, err := batchByID(ctx, tx, id)
		out = PayeeBatchReview{PayeeBatch: b, Items: entries}
		return err
	})
	return out, err
}

// DecidePayeeBatch confirms every waiting entry but the ones sent back, or
// (approve false) sends the whole list back. Sending back needs a reason.
func (s *Store) DecidePayeeBatch(ctx context.Context, id uuid.UUID, approve bool, note, sharedReason string, shared []PayeeSharedReason, rejected []PayeeBatchRejection, actorNo string) (PayeeBatchResult, error) {
	note, sharedReason = strings.TrimSpace(note), strings.TrimSpace(sharedReason)
	if strings.TrimSpace(actorNo) == "" {
		return PayeeBatchResult{}, ErrForbidden
	}
	if !approve && note == "" {
		return PayeeBatchResult{}, refuse("say why, so whoever entered them knows what to correct")
	}
	if approve {
		if _, err := s.payeeKeyring(false); err != nil {
			return PayeeBatchResult{}, err
		}
	}
	reasons := map[uuid.UUID]string{}
	for _, r := range rejected {
		r.Note = strings.TrimSpace(r.Note)
		if r.Note == "" {
			return PayeeBatchResult{}, refuse("say why each entry is sent back")
		}
		reasons[r.ID] = r.Note
	}
	// A reason for one entry's shared number beats the list's.
	sharedFor := map[uuid.UUID]string{}
	for _, r := range shared {
		sharedFor[r.ID] = strings.TrimSpace(r.Reason)
	}
	var out PayeeBatchResult
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		entries, err := lockBatch(ctx, tx, id, actorNo)
		if err != nil {
			return err
		}
		waiting := map[uuid.UUID]bool{}
		for _, e := range entries {
			waiting[e.ID] = true
		}
		for rid := range reasons {
			if !waiting[rid] {
				return refuse("an entry sent back is not waiting in this list")
			}
		}
		// Entries about to be confirmed whose number somebody else holds need a
		// reason; all are named, and nothing is half decided.
		confirming := map[uuid.UUID]string{}
		if approve {
			var missing []string
			for i := range entries {
				e := &entries[i]
				if _, back := reasons[e.ID]; back {
					continue
				}
				if err := s.withHolders(ctx, tx, e); err != nil {
					return err
				}
				if !e.SharedNumber {
					continue
				}
				r := sharedFor[e.ID]
				if r == "" {
					r = sharedReason
				}
				if r == "" {
					missing = append(missing, e.EmployeeNo+": "+sharedNote(e.SharedWith))
					continue
				}
				confirming[e.ID] = r
			}
			if len(missing) > 0 {
				return refuse("%s; give sharedReason (for the list, or per entry in sharedReasons), or send those entries back", strings.Join(missing, " | "))
			}
		}
		for _, e := range entries {
			why, back := reasons[e.ID]
			switch {
			case back:
				out.RejectedNow++
				err = decideLocked(ctx, tx, e, false, why, "", actorNo)
			case approve:
				out.ConfirmedNow++
				err = decideLocked(ctx, tx, e, true, note, confirming[e.ID], actorNo)
			default:
				out.RejectedNow++
				err = decideLocked(ctx, tx, e, false, note, "", actorNo)
			}
			if err != nil {
				return err
			}
		}
		b, err := batchByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if p, err := findStaffer(ctx, tx, b.SubmittedBy); err == nil {
			title := fmt.Sprintf("Payment details %s: %d confirmed, %d sent back", b.Ref, out.ConfirmedNow, out.RejectedNow)
			if err := notice(ctx, tx, p.id, title, "/payee-accounts"); err != nil {
				return err
			}
		}
		out.PayeeBatch = b
		return nil
	})
	return out, err
}

// WithdrawPayeeBatch takes back every entry of a list still waiting. Only who
// submitted it may.
func (s *Store) WithdrawPayeeBatch(ctx context.Context, id uuid.UUID, actorNo string, scope PayeeScope) (PayeeBatchDetail, error) {
	var out PayeeBatchDetail
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		b, err := batchByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := scope.allowsSite(b.Site); err != nil {
			return err
		}
		if !sameNo(b.SubmittedBy, actorNo) {
			return refuse("only who submitted this list can take it back")
		}
		rows, err := tx.Query(ctx, `UPDATE erp_staff_payee_accounts SET status = 'withdrawn', decided_by_employee_no = $2,
			decided_at = NOW(), decision_note = 'Withdrawn' WHERE batch_id = $1 AND status = 'pending' RETURNING id`, id, actorNo)
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		for rows.Next() {
			var x uuid.UUID
			if err := rows.Scan(&x); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return refuse("nothing in this list is waiting")
		}
		for _, x := range ids {
			if err := payeeEvent(ctx, tx, x, "withdrawn", actorNo, ""); err != nil {
				return err
			}
		}
		out, err = batchDetail(ctx, tx, id)
		return err
	})
	return out, err
}

// ---------------------------------------------------------------------------
// One-off import of the free-text mobile_money on casual workers' records
// ---------------------------------------------------------------------------

// ImportSkip is a casual worker the import could not use, and why.
type ImportSkip struct {
	WorkerNo string `json:"worker_no"`
	Name     string `json:"name"`
	Reason   string `json:"reason"`
}

// PayeeImportResult is what the import did. Batch is empty when nothing could be used.
type PayeeImportResult struct {
	Batch    string       `json:"batch"`
	Imported int          `json:"imported"`
	Skipped  []ImportSkip `json:"skipped"`
}

var (
	mtnPrefix    = regexp.MustCompile(`^0(76|77|78|39)`)
	airtelPrefix = regexp.MustCompile(`^0(70|74|75|20)`)
	phoneInText  = regexp.MustCompile(`\+?\d[\d ()-]{7,}\d`)
)

// guessMobileMoney reads a free-text wallet note ("MTN 0771 234 567") as a
// provider and a number, or says why it cannot.
func guessMobileMoney(text string) (provider, number string, reason string) {
	m := phoneInText.FindString(text)
	if m == "" {
		return "", "", "no phone number in the text"
	}
	number = digitsOnly(m)
	if strings.HasPrefix(number, "256") && len(number) == 12 {
		number = "0" + number[3:]
	}
	if n := len(number); n < 9 || n > 15 {
		return "", "", "the number is not 9 to 15 digits"
	}
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "airtel"):
		provider = "airtel"
	case strings.Contains(lower, "mtn"):
		provider = "mtn"
	case mtnPrefix.MatchString(number):
		provider = "mtn"
	case airtelPrefix.MatchString(number):
		provider = "airtel"
	default:
		return "", "", "cannot tell MTN from Airtel"
	}
	return provider, number, ""
}

// ImportCasualMobileMoney turns the mobile_money text on working casual
// workers' records (typed by anybody, never checked) into details waiting to be
// confirmed, as one list. It never confirms anything: the text is not trusted,
// so somebody else checks each number with the worker. Workers who already
// have details waiting or confirmed are left alone. site narrows it to one site.
func (s *Store) ImportCasualMobileMoney(ctx context.Context, site, actorNo string) (PayeeImportResult, error) {
	site = strings.TrimSpace(site)
	if strings.TrimSpace(actorNo) == "" {
		return PayeeImportResult{}, ErrForbidden
	}
	if _, err := s.payeeKeyring(false); err != nil {
		return PayeeImportResult{}, err
	}
	res := PayeeImportResult{Skipped: []ImportSkip{}}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT c.worker_no, c.name, c.mobile_money FROM erp_casual_workers c
			WHERE c.status = 'working' AND TRIM(c.mobile_money) <> '' AND ($1 = '' OR LOWER(c.site) = LOWER($1))
			AND NOT EXISTS (SELECT 1 FROM erp_staff_payee_accounts a WHERE a.casual_id = c.id AND a.status IN ('pending', 'confirmed'))
			ORDER BY c.worker_no`, site)
		if err != nil {
			return err
		}
		type cand struct{ no, name, text string }
		var cands []cand
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.no, &c.name, &c.text); err != nil {
				rows.Close()
				return err
			}
			cands = append(cands, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var batchID uuid.UUID
		var ref string
		for _, c := range cands {
			provider, number, why := guessMobileMoney(c.text)
			in := PayeeAccountInput{Method: "mobile_money", Provider: provider, AccountName: c.name, AccountNumber: number}
			if why == "" {
				var err error
				if in, err = in.clean(); err != nil {
					why = strings.TrimPrefix(err.Error(), "conflict: ")
				}
			}
			if why != "" {
				res.Skipped = append(res.Skipped, ImportSkip{WorkerNo: c.no, Name: c.name, Reason: why})
				continue
			}
			if batchID == uuid.Nil {
				if batchID, ref, err = newBatch(ctx, tx, site, "Imported from the mobile-money text on casual workers' records; check each number with the worker", actorNo); err != nil {
					return err
				}
			}
			who, _, err := casualPayee(ctx, tx, c.no)
			if err != nil {
				return err
			}
			if _, err := s.insertPayee(ctx, tx, who, in, actorNo, &batchID, "imported from free text"); err != nil {
				return err
			}
			res.Imported++
		}
		res.Batch = ref
		return nil
	})
	return res, err
}

// CasualExists tells a worker who has no details yet from a number nobody has.
func (s *Store) CasualExists(ctx context.Context, workerNo string) bool {
	var ok bool
	_ = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM erp_casual_workers WHERE worker_no = $1)`, strings.TrimSpace(workerNo)).Scan(&ok)
	return ok
}
