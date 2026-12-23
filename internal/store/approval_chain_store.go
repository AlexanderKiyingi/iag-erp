/*
The payroll and leave desk lists as stored, editable chains
(APPROVAL_CHAINS_FROM_DB, default off).

With the switch off nothing here runs and approval_chain.go behaves exactly as
before: the desks are the Go slices. With it on, each desk list is a chainstore
chain -- versioned, changed by draft then confirm, a second person for payroll
because it moves money -- seeded on first start from those same slices, so
nothing changes until somebody edits one.

What the stored chain decides: which desks there are, in what order, who may
act at each (exact groups, or role patterns), and the permission a desk asks
for. What stays in code, on purpose:

  - the terminal hops. Reaching ceo_approved still calls ApprovePayrollRun,
    reaching paid still calls PostPayrollRun, reaching approved on leave still
    calls DecideLeaveRequest, with their own guards (self-approval, the
    posted-period index, the leave balance). Those desks are RequiredDesks, so a
    change that removes one is refused.
  - the permission each terminal hop needs (erp.approve_payroll,
    erp.post_payroll, erp.approve_leave). A stored desk can ask for more, never
    for less.
  - who pays. Payroll posting is still HR's run and Finance's release.

A run or leave request pins the version it entered the chain on (chain_key,
"payroll_run@2") and keeps walking that version after the chain is edited.
*/
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

// ChainStoreService is the service name the chainstore rows carry.
const ChainStoreService = "erp"

// anyoneRole is the role pattern the seeded desks carry. Today's desks are held
// by whoever has the permission the hop needs, not by a group; a chain needs
// at least one holder rule, and this one says "no group restriction".
const anyoneRole = ".*"

// deskDef is a code-defined desk: the stage it records and the permission the
// code asks for there today.
type deskDef struct {
	stage, label, perm string
}

var payrollDeskDefs = []deskDef{
	{"submitted", "Submitted", "erp.run_payroll"},
	{"accounts_approved", "Accounts approval", "erp.run_payroll"},
	{"gm_approved", "GM approval", "erp.run_payroll"},
	{"ceo_approved", "CEO approval", "erp.approve_payroll"},
	{"paid", "Finance release", "erp.post_payroll"},
}

var leaveDeskDefs = []deskDef{
	{"submitted", "Submitted", "erp.change_leave"},
	{"hod_approved", "Head of department", "erp.change_leave"},
	{"approved", "Decision", "erp.approve_leave"},
}

func chainFromDefs(key, label, terminal string, defs []deskDef) approvalchain.Chain {
	c := approvalchain.Chain{Key: key, Label: label, TerminalLabel: terminal}
	for _, d := range defs {
		c.Desks = append(c.Desks, approvalchain.Desk{
			Key:          approvalchain.DeskKey(d.stage),
			Label:        d.label,
			RolePatterns: []string{anyoneRole},
			RequiredPerm: d.perm,
		})
	}
	return c
}

// ChainDefaults are the two chains as the code defines them today.
func ChainDefaults() []chainstore.Default {
	return []chainstore.Default{
		{
			Chain:      chainFromDefs(string(SubjectPayrollRun), "Payroll run", "Paid", payrollDeskDefs),
			MovesMoney: true,
			// The code acts on these two: approve and post.
			RequiredDesks: []approvalchain.DeskKey{"ceo_approved", "paid"},
		},
		{
			Chain:         chainFromDefs(string(SubjectLeaveRequest), "Leave request", "Approved", leaveDeskDefs),
			MovesMoney:    false,
			RequiredDesks: []approvalchain.DeskKey{"approved"},
		},
	}
}

// UseChainStore switches the desk lists to chainstore. Call once at startup,
// after migrations.
func (s *Store) UseChainStore(ctx context.Context) error {
	cs, err := chainstore.New(s.pool, ChainStoreService, ChainDefaults())
	if err != nil {
		return err
	}
	if err := cs.EnsureSchema(ctx); err != nil {
		return err
	}
	if err := cs.Seed(ctx); err != nil {
		return err
	}
	s.chains = cs
	return nil
}

// ChainStore is the store when APPROVAL_CHAINS_FROM_DB is on, else nil.
func (s *Store) ChainStore() *chainstore.Store {
	if s == nil {
		return nil
	}
	return s.chains
}

// chainView is what one subject's hops are judged against.
type chainView struct {
	stages []string
	// pin is the version key to record on the row ("" when the switch is off).
	pin string
}

// stagesOf is draft followed by the desks of a stored version.
func stagesOf(def chainstore.Definition) []string {
	out := []string{StageDraft}
	for _, d := range def.Desks {
		out = append(out, normaliseStage(d.Key))
	}
	return out
}

// chainView reads the row's pinned key (pinning the active version if it has
// none yet) and returns the stages of that version.
func (s *Store) chainView(ctx context.Context, subject ApprovalSubject, table string, id uuid.UUID) (chainView, error) {
	if s.chains == nil {
		return chainView{stages: ChainStages(subject)}, nil
	}
	def, key, err := s.chainDefinition(ctx, subject, table, id)
	if err != nil {
		return chainView{}, err
	}
	return chainView{stages: stagesOf(def), pin: key}, nil
}

func chainTable(subject ApprovalSubject) string {
	if subject == SubjectLeaveRequest {
		return "erp_leave_requests"
	}
	return "erp_payroll_runs"
}

// chainDefinition returns the version the row is pinned to and the key to
// store; a row with no pin yet gets the active version, pinned.
func (s *Store) chainDefinition(ctx context.Context, subject ApprovalSubject, table string, id uuid.UUID) (chainstore.Definition, string, error) {
	var key string
	if err := s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT chain_key FROM %s WHERE id = $1`, table), id).Scan(&key); err != nil {
		return chainstore.Definition{}, "", mapNoRows(err)
	}
	if key == "" {
		pinned, err := s.chains.Pin(ctx, string(subject))
		if err != nil {
			return chainstore.Definition{}, "", err
		}
		key = pinned
	}
	base, v := chainstore.SplitKey(key)
	var (
		def chainstore.Definition
		err error
	)
	if v > 0 {
		def, err = s.chains.Version(ctx, base, v)
	} else {
		def, err = s.chains.ActiveOne(ctx, base)
	}
	if err != nil {
		return chainstore.Definition{}, "", err
	}
	return def, key, nil
}

// ChainStagesFor lists the stages one subject walks: its pinned version's when
// the switch is on, the code's otherwise. Also returns the pinned key.
func (s *Store) ChainStagesFor(ctx context.Context, subject ApprovalSubject, id uuid.UUID) ([]string, string, error) {
	if s.chains == nil {
		return ChainStages(subject), "", nil
	}
	def, key, err := s.chainDefinition(ctx, subject, chainTable(subject), id)
	if err != nil {
		return nil, "", err
	}
	return stagesOf(def), key, nil
}

// ChainDeskFor returns the stored desk a hop to toStage arrives at, on the
// version the subject is pinned to. ok is false when the switch is off or the
// stage is not a desk of that version.
func (s *Store) ChainDeskFor(ctx context.Context, subject ApprovalSubject, id uuid.UUID, toStage string) (chainstore.DeskDef, bool, error) {
	if s.chains == nil {
		return chainstore.DeskDef{}, false, nil
	}
	def, _, err := s.chainDefinition(ctx, subject, chainTable(subject), id)
	if err != nil {
		return chainstore.DeskDef{}, false, err
	}
	want := normaliseStage(toStage)
	for _, d := range def.Desks {
		if normaliseStage(d.Key) == want {
			return d, true, nil
		}
	}
	return chainstore.DeskDef{}, false, nil
}

// DeskRestrictsHolders reports whether a stored desk names who may act at it.
// The seeded desks do not: they are open to whoever holds the permission.
func DeskRestrictsHolders(d chainstore.DeskDef) bool {
	if len(d.Groups) > 0 {
		return true
	}
	if len(d.RolePatterns) == 0 {
		return false
	}
	return !(len(d.RolePatterns) == 1 && strings.TrimSpace(d.RolePatterns[0]) == anyoneRole)
}

func mapNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
