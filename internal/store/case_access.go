package store

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrSubjectInvestigates blocks naming the person a case is about as the one
// who investigates it.
var ErrSubjectInvestigates = errors.New("the person a case is about cannot investigate it")

// caseTold is true once the person has been told formally: a notice was sent, a
// hearing set or a decision given. Moving back to investigation does not undo that, so it reads
// the history and not the current status.
const caseTold = `(dc.notice_on IS NOT NULL OR EXISTS (SELECT 1 FROM erp_disciplinary_events ev
	WHERE ev.case_id = dc.id AND ev.to_status IN ('hearing_scheduled', 'decided')))`

func (c *DisciplinaryCase) told() bool {
	if c.NoticeOn != nil {
		return true
	}
	for _, e := range c.Events {
		if e.ToStatus == "hearing_scheduled" || e.ToStatus == "decided" {
			return true
		}
	}
	return false
}

// forSubject keeps what the person has been told and drops the working file:
// the allegation as written, who reported, investigated and decided, the notes
// and the history. An outcome can be pencilled in early, so it waits for the
// decision.
func (c DisciplinaryCase) forSubject() DisciplinaryCase {
	c.AboutYou = true
	c.Description, c.SanctionNotes = "", ""
	c.ReportedBy, c.InvestigatorNo, c.DecidedBy = nil, nil, nil
	c.Events = nil
	if c.DecidedOn == nil {
		c.Outcome, c.AppealDeadline = "", nil
	}
	return c
}

// GetCaseFor is GetCase as viewerNo may see it. A case about the viewer does
// not exist for them until they have been told.
func (s *Store) GetCaseFor(ctx context.Context, id uuid.UUID, viewerNo string) (*DisciplinaryCase, error) {
	c, err := s.GetCase(ctx, id)
	if err != nil || viewerNo == "" || c.EmployeeNo != viewerNo {
		return c, err
	}
	if !c.told() {
		return nil, ErrNotFound
	}
	own := c.forSubject()
	return &own, nil
}

// CaseEmployeeNo is who the case with this id is about, or "" when the text is
// not a case's id. Attachments hold their owner as plain text.
func (s *Store) CaseEmployeeNo(ctx context.Context, caseID string) (string, error) {
	var no string
	err := s.pool.QueryRow(ctx, `
		SELECT e.employee_no FROM erp_disciplinary_cases dc
		JOIN erp_employees e ON e.id = dc.employee_id
		WHERE dc.id::text = LOWER(TRIM($1))`, caseID).Scan(&no)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return no, err
}

// CaseFileView is which case documents a caller may reach: none without the
// grant, and never those about themselves.
type CaseFileView struct {
	Allowed  bool
	CallerNo string
}

// IsCaseFile reports whether a file was uploaded against a disciplinary case.
func IsCaseFile(module, entity string) bool {
	return strings.Contains(strings.ToLower(module+" "+entity), "disciplin")
}

// caseFileFilter takes the view as its last two arguments ($%[1]d allowed,
// $%[2]d caller). A file added while the case form was still open carries a
// placeholder owner, and only the case's own text points at it, so both ways of
// belonging to a case are checked.
const caseFileFilter = `(
	$%[1]d::boolean OR NOT (
		erp_attachments.owner_module || ' ' || erp_attachments.owner_entity ILIKE '%%disciplin%%'
		OR EXISTS (SELECT 1 FROM erp_disciplinary_cases dc WHERE ` + fileOfCase + `))
) AND NOT EXISTS (
	SELECT 1 FROM erp_disciplinary_cases dc JOIN erp_employees e ON e.id = dc.employee_id
	WHERE e.employee_no = $%[2]d::text AND ` + fileOfCase + `)`

const fileOfCase = `(dc.id::text = erp_attachments.owner_record_id
	OR strpos(dc.description, erp_attachments.id::text) > 0)`
