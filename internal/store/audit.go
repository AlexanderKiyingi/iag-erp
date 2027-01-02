package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

/*
Internal audit: seven registers the Auditor app keeps here.

Each register is a table of its own. A link to another register (a workpaper's
engagement, a recommendation's finding) is a real reference; the app still
sends and reads the other record's reference or name. Codes are made here.
Every change is written to erp_audit_trail in the same transaction, and that
table refuses edits and deletes. Nothing is deleted: a control is retired, an
engagement closed.
*/

type auditKind int

const (
	auditText auditKind = iota
	auditDate
	auditEnum
)

type auditField struct {
	Key, Col, Label string
	Kind            auditKind
	Required        bool
	Options         []string
	Default         string
}

type auditLink struct {
	Key, Col, Label string
	Module          string
	Required        bool
}

type auditSpec struct {
	Module, Table, Prefix, Noun string
	Fields                      []auditField
	Links                       []auditLink
	// LockedStatus: a record in it is not edited, only reopened with a reason.
	LockedStatus string
	// check runs on the values as they will be stored.
	check func(v map[string]string) error
}

func txt(key, col, label string, req bool) auditField {
	return auditField{Key: key, Col: col, Label: label, Required: req}
}

// attach is the app's list of stored files (it keeps the files in the document service).
func attach() auditField { return txt("attachments", "attachments", "Attachments", false) }
func dt(key, col, label string) auditField {
	return auditField{Key: key, Col: col, Label: label, Kind: auditDate}
}
func enum(key, label string, req bool, def string, opts ...string) auditField {
	return auditField{Key: key, Col: key, Label: label, Kind: auditEnum, Required: req, Options: opts, Default: def}
}

var (
	auditLevels = []string{"Effective", "Partially effective", "Ineffective", "Not tested"}
	auditSpecs  = []*auditSpec{
		{Module: "engagements", Table: "erp_audit_engagements", Prefix: "ENG", Noun: "engagement", LockedStatus: "Closed",
			Fields: []auditField{
				txt("name", "name", "Engagement", true), txt("auditee", "auditee", "Area / auditee", false),
				txt("lead", "lead", "Lead auditor", false), txt("period", "period", "Period", false),
				dt("startDate", "start_date", "Start date"), dt("endDate", "end_date", "End date"),
				enum("risk", "Risk", true, "", "High", "Medium", "Low"), txt("objective", "objective", "Objective", false),
				attach(),
				enum("status", "Status", false, "Planned", "Planned", "Fieldwork", "Review", "Reported", "Closed"),
			},
			check: func(v map[string]string) error {
				if v["startDate"] != "" && v["endDate"] != "" && v["endDate"] < v["startDate"] {
					return invalid("The end date is before the start date")
				}
				return nil
			}},
		{Module: "audit-programs", Table: "erp_audit_programs", Prefix: "PRG", Noun: "audit program",
			Fields: []auditField{
				txt("name", "name", "Procedure", true), txt("objective", "objective", "Objective", false),
				txt("procedure", "procedure", "Procedure", true),
				enum("status", "Status", false, "Not started", "Not started", "In progress", "Done", "N/A"),
			},
			Links: []auditLink{
				{Key: "engagement", Col: "engagement_id", Label: "Engagement", Module: "engagements", Required: true},
				{Key: "control", Col: "control_id", Label: "Control", Module: "controls"},
			}},
		{Module: "workpapers", Table: "erp_audit_workpapers", Prefix: "WP", Noun: "workpaper", LockedStatus: "Final",
			Fields: []auditField{
				txt("name", "name", "Workpaper", true), txt("preparer", "preparer", "Preparer", false),
				txt("reviewer", "reviewer", "Reviewer", false), dt("date", "work_date", "Date"),
				txt("notes", "notes", "Conclusion", false), attach(),
				enum("status", "Status", false, "Draft", "Draft", "Prepared", "Reviewed", "Final"),
			},
			Links: []auditLink{{Key: "engagement", Col: "engagement_id", Label: "Engagement", Module: "engagements", Required: true}},
			check: func(v map[string]string) error {
				if v["reviewer"] != "" && strings.EqualFold(v["reviewer"], v["preparer"]) {
					return invalid("The reviewer cannot be the person who prepared the workpaper")
				}
				if (v["status"] == "Reviewed" || v["status"] == "Final") && v["reviewer"] == "" {
					return invalid("A reviewer is needed before a workpaper is marked %s", v["status"])
				}
				return nil
			}},
		{Module: "findings", Table: "erp_audit_findings", Prefix: "FND", Noun: "finding",
			Fields: []auditField{
				txt("name", "name", "Finding", true), enum("severity", "Severity", true, "", "Low", "Medium", "High", "Critical"),
				txt("owner", "owner", "Owner", false), dt("dueDate", "due_date", "Due date"),
				txt("criteria", "criteria", "Criteria", false), txt("condition", "condition", "Condition", true),
				txt("cause", "cause", "Cause", false), txt("effect", "effect", "Effect", false),
				txt("recommendation", "recommendation", "Recommendation", false), attach(),
				enum("status", "Status", false, "Open", "Open", "Management response", "Agreed", "Closed", "Disputed"),
			},
			Links: []auditLink{{Key: "engagement", Col: "engagement_id", Label: "Engagement", Module: "engagements", Required: true}}},
		{Module: "controls", Table: "erp_audit_controls", Prefix: "CTL", Noun: "control",
			Fields: []auditField{
				txt("name", "name", "Control", true), txt("process", "process", "Process", true), txt("owner", "owner", "Owner", false),
				enum("frequency", "Frequency", true, "", "Daily", "Weekly", "Monthly", "Quarterly", "Annual", "Ad hoc"),
				enum("design", "Design", false, "Not tested", auditLevels...),
				enum("operating", "Operating effectiveness", false, "Not tested", auditLevels...),
				txt("description", "description", "Description", false),
				enum("status", "Status", false, "Active", "Active", "Retired"),
			}},
		{Module: "recommendations", Table: "erp_audit_recommendations", Prefix: "REC", Noun: "recommendation",
			Fields: []auditField{
				txt("name", "name", "Recommendation", true), txt("owner", "owner", "Owner", true),
				dt("dueDate", "due_date", "Due date"), enum("priority", "Priority", true, "", "Low", "Medium", "High"),
				txt("action", "action", "Agreed action", true),
				// Overdue is read from the due date; it is accepted and ignored here.
				enum("status", "Status", false, "Open", "Open", "In progress", "Implemented", "Overdue", "Closed"),
			},
			Links: []auditLink{{Key: "finding", Col: "finding_id", Label: "Finding", Module: "findings", Required: true}}},
		{Module: "audit-follow-ups", Table: "erp_audit_follow_ups", Prefix: "FUP", Noun: "follow-up",
			Fields: []auditField{
				txt("name", "name", "Follow-up", true), txt("auditor", "auditor", "Auditor", false), dt("date", "follow_date", "Date"),
				enum("result", "Result", false, "Open", "Open", "Partially implemented", "Implemented", "Not implemented"),
				txt("notes", "notes", "Notes", false), attach(),
				enum("status", "Status", false, "Scheduled", "Scheduled", "Done", "Cancelled"),
			},
			Links: []auditLink{{Key: "recommendation", Col: "recommendation_id", Label: "Recommendation", Module: "recommendations", Required: true}}},
	}
)

// AuditSpec finds a register by its name in the route.
func auditSpecFor(module string) *auditSpec {
	for _, s := range auditSpecs {
		if s.Module == module {
			return s
		}
	}
	return nil
}

// AuditRegister reports whether module is one of the seven.
func AuditRegister(module string) bool { return auditSpecFor(module) != nil }

var errOverdueTyped = invalid("Overdue is worked out from the due date. Leave the status as Open or In progress")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrBadInput}, args...)...)
}

// AuditReason is the words of a refused or invalid save, and whether it is one.
func AuditReason(err error) (string, bool) {
	if errors.Is(err, ErrBadInput) && err != ErrBadInput {
		return strings.TrimPrefix(err.Error(), ErrBadInput.Error()+": "), true
	}
	return "", false
}

// AuditActor is who made a change.
type AuditActor struct{ Name, Email string }

// AuditListFilter narrows a list. Links holds link-key → reference or name.
type AuditListFilter struct {
	Search, Status string
	Links          map[string]string
	Limit, Offset  int
}

// AuditPage is one page of a register.
type AuditPage struct {
	Items  []map[string]any `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

// statusExpr is the status as shown: a recommendation still open after its
// due date is Overdue.
func (sp *auditSpec) statusExpr() string {
	if sp.Module == "recommendations" {
		return `CASE WHEN t.status IN ('Open','In progress') AND t.due_date < CURRENT_DATE THEN 'Overdue' ELSE t.status END`
	}
	return "t.status"
}

func (f auditField) sel() string {
	if f.Kind == auditDate {
		return fmt.Sprintf(`COALESCE(to_char(t.%s, 'YYYY-MM-DD'), '')`, f.Col)
	}
	return "t." + f.Col
}

// selectList is what every read asks for: id, code, the fields, each link as
// its name and its reference, then the two stamps. Returned with the keys.
func (sp *auditSpec) selectList() (string, []string) {
	exprs := []string{"t.id::text", "t.code"}
	keys := []string{"id", "code"}
	for _, f := range sp.Fields {
		e := f.sel()
		if f.Key == "status" {
			e = sp.statusExpr()
		}
		exprs = append(exprs, e)
		keys = append(keys, f.Key)
	}
	for _, l := range sp.Links {
		ref := auditSpecFor(l.Module)
		exprs = append(exprs,
			fmt.Sprintf(`COALESCE((SELECT r.name FROM %s r WHERE r.id = t.%s), '')`, ref.Table, l.Col),
			fmt.Sprintf(`COALESCE((SELECT r.code FROM %s r WHERE r.id = t.%s), '')`, ref.Table, l.Col))
		keys = append(keys, l.Key, l.Key+"Code")
	}
	for _, c := range []string{"created_at", "updated_at"} {
		exprs = append(exprs, fmt.Sprintf(`to_char(t.%s AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')`, c))
	}
	keys = append(keys, "createdAt", "updatedAt")
	return strings.Join(exprs, ", "), keys
}

func scanRow(row pgx.Row, n int, keys []string) (map[string]any, error) {
	vals := make([]string, n)
	dest := make([]any, n)
	for i := range vals {
		dest[i] = &vals[i]
	}
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	out := make(map[string]any, n)
	for i, k := range keys {
		out[k] = vals[i]
	}
	return out, nil
}

// ListAudit pages a register, newest first.
func (s *Store) ListAudit(ctx context.Context, module string, f AuditListFilter) (AuditPage, error) {
	sp := auditSpecFor(module)
	if sp == nil {
		return AuditPage{}, ErrNotFound
	}
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 1000
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	sel, keys := sp.selectList()

	args := []any{}
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	where := []string{"TRUE"}
	if q := strings.TrimSpace(f.Search); q != "" {
		p := arg("%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%")
		parts := []string{"t.code"}
		for _, fd := range sp.Fields {
			if fd.Kind != auditDate {
				parts = append(parts, "t."+fd.Col)
			}
		}
		for _, l := range sp.Links {
			ref := auditSpecFor(l.Module)
			parts = append(parts, fmt.Sprintf(`(SELECT r.name || ' ' || r.code FROM %s r WHERE r.id = t.%s)`, ref.Table, l.Col))
		}
		where = append(where, fmt.Sprintf(`concat_ws(' ', %s) ILIKE %s`, strings.Join(parts, ", "), p))
	}
	if st := strings.TrimSpace(f.Status); st != "" {
		where = append(where, fmt.Sprintf(`(%s) = %s`, sp.statusExpr(), arg(st)))
	}
	for _, l := range sp.Links {
		ref := auditSpecFor(l.Module)
		if v := strings.TrimSpace(f.Links[l.Key]); v != "" {
			p := arg(strings.ToLower(v))
			where = append(where, fmt.Sprintf(`t.%s IN (SELECT r.id FROM %s r WHERE lower(r.code) = %s OR lower(r.name) = %s)`, l.Col, ref.Table, p, p))
		}
	}
	q := fmt.Sprintf(`SELECT %s, count(*) OVER() FROM %s t WHERE %s ORDER BY t.created_at DESC, t.code DESC LIMIT %s OFFSET %s`,
		sel, sp.Table, strings.Join(where, " AND "), arg(f.Limit), arg(f.Offset))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return AuditPage{}, err
	}
	defer rows.Close()
	page := AuditPage{Items: []map[string]any{}, Limit: f.Limit, Offset: f.Offset}
	n := len(keys)
	for rows.Next() {
		vals := make([]string, n)
		dest := make([]any, 0, n+1)
		for i := range vals {
			dest = append(dest, &vals[i])
		}
		var total int
		dest = append(dest, &total)
		if err := rows.Scan(dest...); err != nil {
			return AuditPage{}, err
		}
		item := make(map[string]any, n)
		for i, k := range keys {
			item[k] = vals[i]
		}
		page.Items = append(page.Items, item)
		page.Total = total
	}
	return page, rows.Err()
}

// GetAudit reads one record.
func (s *Store) GetAudit(ctx context.Context, module string, id uuid.UUID) (map[string]any, error) {
	return s.getAudit(ctx, s.pool, module, id)
}

func (s *Store) getAudit(ctx context.Context, q querier, module string, id uuid.UUID) (map[string]any, error) {
	sp := auditSpecFor(module)
	if sp == nil {
		return nil, ErrNotFound
	}
	sel, keys := sp.selectList()
	return scanRow(q.QueryRow(ctx, fmt.Sprintf(`SELECT %s FROM %s t WHERE t.id = $1`, sel, sp.Table), id), len(keys), keys)
}

// asText turns a JSON value into the text the register keeps.
func asText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strings.TrimSpace(fmt.Sprint(x))
	case bool:
		return fmt.Sprint(x)
	}
	return ""
}

// resolveLink finds the record a reference or name points at.
func resolveLink(ctx context.Context, q querier, l auditLink, text string) (uuid.UUID, error) {
	ref := auditSpecFor(l.Module)
	low := strings.ToLower(strings.TrimSpace(text))
	var ids []uuid.UUID
	for _, col := range []string{"code", "name"} {
		rows, err := q.Query(ctx, fmt.Sprintf(`SELECT id FROM %s WHERE lower(%s) = $1 LIMIT 2`, ref.Table, col), low)
		if err != nil {
			return uuid.Nil, err
		}
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return uuid.Nil, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) == 1 {
			return ids[0], nil
		}
		if len(ids) > 1 {
			return uuid.Nil, invalid("More than one %s is called %q. Use its reference", ref.Noun, text)
		}
	}
	return uuid.Nil, invalid("%s %q was not found. Use its reference or name as listed", l.Label, text)
}

// canonical returns the listed spelling of an option, ignoring case.
func (f auditField) canonical(v string) (string, bool) {
	for _, o := range f.Options {
		if strings.EqualFold(o, v) {
			return o, true
		}
	}
	return "", false
}

type auditValues struct {
	text  map[string]string // by key: fields, and links as the text given
	links map[string]uuid.UUID
}

// normalise checks one field's value and returns its stored form.
func (sp *auditSpec) normalise(f auditField, raw string, creating bool) (string, error) {
	v := strings.TrimSpace(raw)
	switch f.Kind {
	case auditDate:
		if v == "" {
			return "", nil
		}
		if _, err := time.Parse(dayLayout, v); err != nil {
			return "", invalid("%s must be a date like 2027-01-31", f.Label)
		}
	case auditEnum:
		if v == "" {
			if f.Default != "" {
				return f.Default, nil
			}
			return "", invalid("%s is required", f.Label)
		}
		c, ok := f.canonical(v)
		if !ok {
			return "", invalid("%s must be one of: %s", f.Label, strings.Join(f.Options, ", "))
		}
		return c, nil
	default:
		if f.Required && v == "" {
			return "", invalid("%s is required", f.Label)
		}
	}
	return v, nil
}

// CreateAudit adds a record and writes the trail row with it.
func (s *Store) CreateAudit(ctx context.Context, module string, in map[string]any, who AuditActor) (map[string]any, error) {
	sp := auditSpecFor(module)
	if sp == nil {
		return nil, ErrNotFound
	}
	var out map[string]any
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		vals := map[string]string{}
		for _, f := range sp.Fields {
			v := asText(in[f.Key])
			if f.Key == "status" && strings.EqualFold(v, "Overdue") {
				return errOverdueTyped
			}
			n, err := sp.normalise(f, v, true)
			if err != nil {
				return err
			}
			vals[f.Key] = n
		}
		if sp.check != nil {
			if err := sp.check(vals); err != nil {
				return err
			}
		}
		linkIDs := map[string]*uuid.UUID{}
		for _, l := range sp.Links {
			t := asText(in[l.Key])
			if t == "" {
				if l.Required {
					return invalid("%s is required", l.Label)
				}
				linkIDs[l.Key] = nil
				continue
			}
			id, err := resolveLink(ctx, tx, l, t)
			if err != nil {
				return err
			}
			linkIDs[l.Key] = &id
		}
		code, err := nextRef(ctx, tx, sp.Prefix)
		if err != nil {
			return err
		}
		cols := []string{"code", "created_by", "updated_by"}
		args := []any{code, who.label(), who.label()}
		for _, f := range sp.Fields {
			cols = append(cols, f.Col)
			if f.Kind == auditDate && vals[f.Key] == "" {
				args = append(args, nil)
			} else {
				args = append(args, vals[f.Key])
			}
		}
		for _, l := range sp.Links {
			cols = append(cols, l.Col)
			if id := linkIDs[l.Key]; id != nil {
				args = append(args, *id)
			} else {
				args = append(args, nil)
			}
		}
		ph := make([]string, len(cols))
		for i, c := range cols {
			ph[i] = fmt.Sprintf("$%d", i+1)
			if sp.colIsDate(c) {
				ph[i] += "::date"
			}
		}
		var id uuid.UUID
		if err := tx.QueryRow(ctx, fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s) RETURNING id`,
			sp.Table, strings.Join(cols, ", "), strings.Join(ph, ", ")), args...).Scan(&id); err != nil {
			return err
		}
		if out, err = s.getAudit(ctx, tx, module, id); err != nil {
			return err
		}
		return writeAuditTrail(ctx, tx, sp, id, code, vals["name"], "Created", who, createdChanges(sp, out), "")
	})
	return out, err
}

func (sp *auditSpec) colIsDate(col string) bool {
	for _, f := range sp.Fields {
		if f.Col == col && f.Kind == auditDate {
			return true
		}
	}
	return false
}

func (w AuditActor) label() string {
	if w.Name != "" {
		return w.Name
	}
	return w.Email
}

type auditChange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// trailText is what a change names: the files themselves are not copied into the trail.
func trailText(key, v string) string {
	if key != "attachments" || v == "" {
		return v
	}
	var files []json.RawMessage
	if json.Unmarshal([]byte(v), &files) != nil {
		return "files"
	}
	return fmt.Sprintf("%d file(s)", len(files))
}

func createdChanges(sp *auditSpec, rec map[string]any) map[string]auditChange {
	ch := map[string]auditChange{}
	for _, k := range sp.shownKeys() {
		if v, _ := rec[k].(string); v != "" {
			ch[k] = auditChange{To: trailText(k, v)}
		}
	}
	return ch
}

// shownKeys are the keys a change can name: fields, then links by name.
func (sp *auditSpec) shownKeys() []string {
	var keys []string
	for _, f := range sp.Fields {
		keys = append(keys, f.Key)
	}
	for _, l := range sp.Links {
		keys = append(keys, l.Key)
	}
	return keys
}

func writeAuditTrail(ctx context.Context, q querier, sp *auditSpec, id uuid.UUID, code, name, action string, who AuditActor, changes map[string]auditChange, reason string) error {
	js, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO erp_audit_trail (module, record_id, record_code, record_name, action, user_name, user_email, changes, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, sp.Module, id, code, name, action, who.Name, who.Email, js, reason)
	return err
}

// UpdateAudit changes the keys the body names. A record in its locked status
// (a Final workpaper, a Closed engagement) is not edited: it is reopened, by a
// change of status alone with a reason, and then edited.
func (s *Store) UpdateAudit(ctx context.Context, module string, id uuid.UUID, in map[string]any, who AuditActor) (map[string]any, error) {
	sp := auditSpecFor(module)
	if sp == nil {
		return nil, ErrNotFound
	}
	var out map[string]any
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		sel, keys := sp.selectList()
		// The lock keeps two saves of one record from interleaving.
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE id = $1 FOR UPDATE`, sp.Table), id); err != nil {
			return err
		}
		old, err := scanRow(tx.QueryRow(ctx, fmt.Sprintf(`SELECT %s FROM %s t WHERE t.id = $1`, sel, sp.Table), id), len(keys), keys)
		if err != nil {
			return err
		}
		// The status as stored: Overdue is only how it is shown.
		var storedStatus string
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT status FROM %s WHERE id = $1`, sp.Table), id).Scan(&storedStatus); err != nil {
			return err
		}
		oldText := func(k string) string { s, _ := old[k].(string); return s }
		oldVals := map[string]string{}
		for _, f := range sp.Fields {
			oldVals[f.Key] = oldText(f.Key)
		}
		oldVals["status"] = storedStatus

		vals := map[string]string{}
		for k, v := range oldVals {
			vals[k] = v
		}
		changes := map[string]auditChange{}
		for _, f := range sp.Fields {
			raw, sent := in[f.Key]
			if !sent {
				continue
			}
			v := asText(raw)
			if f.Key == "status" && strings.EqualFold(v, "Overdue") {
				if oldText("status") == "Overdue" {
					continue // the row as it was shown; Overdue is never typed
				}
				return errOverdueTyped
			}
			n, err := sp.normalise(f, v, false)
			if err != nil {
				return err
			}
			if n != oldVals[f.Key] {
				vals[f.Key] = n
				changes[f.Key] = auditChange{From: trailText(f.Key, oldVals[f.Key]), To: trailText(f.Key, n)}
			}
		}
		newLinks := map[string]uuid.UUID{}
		for _, l := range sp.Links {
			raw, sent := in[l.Key]
			if !sent {
				continue
			}
			t := asText(raw)
			if t == "" {
				if l.Required {
					return invalid("%s is required", l.Label)
				}
				if oldText(l.Key) != "" {
					newLinks[l.Key] = uuid.Nil
					changes[l.Key] = auditChange{From: oldText(l.Key)}
				}
				continue
			}
			// Unchanged as shown: the same name or reference it came with.
			if strings.EqualFold(t, oldText(l.Key)) || strings.EqualFold(t, oldText(l.Key+"Code")) {
				continue
			}
			lid, err := resolveLink(ctx, tx, l, t)
			if err != nil {
				return err
			}
			newLinks[l.Key] = lid
			name, _ := s.linkName(ctx, tx, l, lid)
			changes[l.Key] = auditChange{From: oldText(l.Key), To: name}
		}
		if len(changes) == 0 {
			out = old
			return nil
		}

		action, reason := "Updated", strings.TrimSpace(asText(in["reopenReason"]))
		if sp.LockedStatus != "" && storedStatus == sp.LockedStatus {
			_, statusMoves := changes["status"]
			if !statusMoves || len(changes) > 1 {
				return refuse("This %s is %s and is not edited. Reopen it with a reason first, then make the change", sp.Noun, strings.ToLower(sp.LockedStatus))
			}
			if reason == "" {
				return refuse("Give a reason to reopen this %s", sp.Noun)
			}
			action = "Reopened"
		}
		if sp.check != nil {
			if err := sp.check(vals); err != nil {
				return err
			}
		}

		sets := []string{"updated_by = $2", "updated_at = NOW()"}
		args := []any{id, who.label()}
		for _, f := range sp.Fields {
			if _, ok := changes[f.Key]; !ok {
				continue
			}
			args = append(args, nilIfEmpty(vals[f.Key], f.Kind == auditDate))
			cast := ""
			if f.Kind == auditDate {
				cast = "::date"
			}
			sets = append(sets, fmt.Sprintf("%s = $%d%s", f.Col, len(args), cast))
		}
		for _, l := range sp.Links {
			lid, ok := newLinks[l.Key]
			if !ok {
				continue
			}
			if lid == uuid.Nil {
				args = append(args, nil)
			} else {
				args = append(args, lid)
			}
			sets = append(sets, fmt.Sprintf("%s = $%d", l.Col, len(args)))
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s WHERE id = $1`, sp.Table, strings.Join(sets, ", ")), args...); err != nil {
			return err
		}
		if out, err = s.getAudit(ctx, tx, module, id); err != nil {
			return err
		}
		return writeAuditTrail(ctx, tx, sp, id, oldText("code"), oldText("name"), action, who, changes, reason)
	})
	return out, err
}

func nilIfEmpty(v string, yes bool) any {
	if yes && v == "" {
		return nil
	}
	return v
}

func (s *Store) linkName(ctx context.Context, q querier, l auditLink, id uuid.UUID) (string, error) {
	var n string
	err := q.QueryRow(ctx, fmt.Sprintf(`SELECT name FROM %s WHERE id = $1`, auditSpecFor(l.Module).Table), id).Scan(&n)
	return n, err
}

// AuditTrailEntry is one row of a record's trail.
type AuditTrailEntry struct {
	ID        int64                  `json:"id"`
	LoggedAt  time.Time              `json:"loggedAt"`
	Action    string                 `json:"action"`
	UserName  string                 `json:"userName"`
	UserEmail string                 `json:"userEmail"`
	Changes   map[string]auditChange `json:"changes"`
	Reason    string                 `json:"reason"`
}

// AuditHistory is the trail of one record, oldest first.
func (s *Store) AuditHistory(ctx context.Context, module string, id uuid.UUID) ([]AuditTrailEntry, error) {
	if auditSpecFor(module) == nil {
		return nil, ErrNotFound
	}
	rows, err := s.pool.Query(ctx, `SELECT id, logged_at, action, user_name, user_email, changes, reason
		FROM erp_audit_trail WHERE module = $1 AND record_id = $2 ORDER BY id`, module, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditTrailEntry{}
	for rows.Next() {
		var e AuditTrailEntry
		var raw []byte
		if err := rows.Scan(&e.ID, &e.LoggedAt, &e.Action, &e.UserName, &e.UserEmail, &raw, &e.Reason); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &e.Changes)
		out = append(out, e)
	}
	return out, rows.Err()
}
