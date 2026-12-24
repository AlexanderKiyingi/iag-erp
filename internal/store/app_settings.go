package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// App settings and form drafts for the HR app. Both lived on the legacy Go
// API, which refuses a platform session, so Settings-page changes and saved
// drafts were lost on reload.

// appSettingNames are the settings the HR app may keep here. Anything else is
// refused: sign-in lists, roles and sessions belong to auth, per-browser
// preferences stay in the browser, and the SMTP details (with their password)
// are not served to every signed-in reader.
var appSettingNames = map[string]bool{
	"manager-settings":       true,
	"enabled-tabs":           true,
	"enabled-tabs-v3":        true,
	"foreign-currencies":     true,
	"exchange-rates":         true,
	"divisions":              true,
	"custom-fields":          true,
	"form-defaults":          true,
	"footers":                true,
	"payslip-items":          true,
	"request-email-contacts": true,
	"email-templates":        true,
	"business-logo":          true,
	"themes":                 true,
	"employee-departments":   true,
	"document-terms":         true,
	"business-profile":       true,
	"document-templates":     true,
	"custom-uganda-banks":    true,
}

// MaxAppSettingBytes bounds one setting; a logo is the largest expected.
const MaxAppSettingBytes = 2 << 20

// IsAppSettingName reports whether the HR app may keep this setting here.
func IsAppSettingName(name string) bool { return appSettingNames[strings.TrimSpace(name)] }

// ErrRevisionConflict is a write against a revision that is no longer current.
var ErrRevisionConflict = errors.New("setting changed since it was read")

// AppSetting is one stored setting.
type AppSetting struct {
	Name     string          `json:"name"`
	Value    json.RawMessage `json:"value"`
	Revision int64           `json:"revision"`
}

// RevisionText is the revision as the HR app carries it.
func (s AppSetting) RevisionText() string {
	if s.Revision == 0 {
		return ""
	}
	return strconv.FormatInt(s.Revision, 10)
}

// ListAppSettings returns every stored setting by name.
func (s *Store) ListAppSettings(ctx context.Context) (map[string]json.RawMessage, error) {
	rows, err := s.pool.Query(ctx, `SELECT name, value FROM erp_app_settings ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var name string
		var value []byte
		if err := rows.Scan(&name, &value); err != nil {
			return nil, err
		}
		out[name] = json.RawMessage(value)
	}
	return out, rows.Err()
}

// GetAppSetting returns one setting; a setting never saved has no value and
// revision 0.
func (s *Store) GetAppSetting(ctx context.Context, name string) (AppSetting, error) {
	out := AppSetting{Name: name}
	if !IsAppSettingName(name) {
		return out, ErrNotFound
	}
	var value []byte
	err := s.pool.QueryRow(ctx, `SELECT value, revision FROM erp_app_settings WHERE name = $1`, name).
		Scan(&value, &out.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Value = json.RawMessage(value)
	return out, nil
}

// PutAppSetting saves a setting. With expected set, the write only lands on
// that revision; otherwise ErrRevisionConflict comes back with the current
// setting, so the caller can show it and try again.
func (s *Store) PutAppSetting(ctx context.Context, name string, value json.RawMessage, expected string, by string) (AppSetting, error) {
	if !IsAppSettingName(name) {
		return AppSetting{Name: name}, ErrNotFound
	}
	if len(value) == 0 || !json.Valid(value) || len(value) > MaxAppSettingBytes {
		return AppSetting{Name: name}, ErrBadInput
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return AppSetting{Name: name}, err
	}
	defer tx.Rollback(ctx)

	var current int64
	var currentValue []byte
	err = tx.QueryRow(ctx, `SELECT revision, value FROM erp_app_settings WHERE name = $1 FOR UPDATE`, name).
		Scan(&current, &currentValue)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return AppSetting{Name: name}, err
	}
	if want := strings.TrimSpace(expected); want != "" {
		if n, perr := strconv.ParseInt(want, 10, 64); perr != nil || n != current {
			return AppSetting{Name: name, Value: json.RawMessage(currentValue), Revision: current}, ErrRevisionConflict
		}
	}
	var saved AppSetting
	saved.Name = name
	var stored []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO erp_app_settings (name, value, revision, updated_by, updated_at)
		VALUES ($1, $2::jsonb, 1, $3, NOW())
		ON CONFLICT (name) DO UPDATE SET
		  value = EXCLUDED.value,
		  revision = erp_app_settings.revision + 1,
		  updated_by = EXCLUDED.updated_by,
		  updated_at = NOW()
		RETURNING value, revision`, name, []byte(value), strings.TrimSpace(by)).Scan(&stored, &saved.Revision)
	if err != nil {
		return AppSetting{Name: name}, err
	}
	saved.Value = json.RawMessage(stored)
	return saved, tx.Commit(ctx)
}

// FormDraft is a form one person saved part-way.
type FormDraft struct {
	ID             uuid.UUID       `json:"id"`
	Module         string          `json:"module"`
	Entity         string          `json:"entity"`
	SourceRecordID string          `json:"sourceRecordId"`
	Title          string          `json:"title"`
	Data           json.RawMessage `json:"data"`
	CreatedAt      time.Time       `json:"createdAt"`
	UpdatedAt      time.Time       `json:"updatedAt"`
}

// FormDraftInput is a draft to save; a nil ID makes a new one.
type FormDraftInput struct {
	ID             *uuid.UUID
	Module         string
	Entity         string
	SourceRecordID string
	Title          string
	Data           json.RawMessage
}

// MaxFormDraftBytes bounds one draft's fields.
const MaxFormDraftBytes = 1 << 20

const draftColumns = `id, module, entity, source_record_id, title, data, created_at, updated_at`

func scanDraft(row pgx.Row) (FormDraft, error) {
	var d FormDraft
	var data []byte
	err := row.Scan(&d.ID, &d.Module, &d.Entity, &d.SourceRecordID, &d.Title, &data, &d.CreatedAt, &d.UpdatedAt)
	d.Data = json.RawMessage(data)
	return d, err
}

// ListFormDrafts is one person's drafts for one form, newest first.
func (s *Store) ListFormDrafts(ctx context.Context, owner, module, entity string) ([]FormDraft, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return []FormDraft{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+draftColumns+` FROM erp_form_drafts
		WHERE owner = $1 AND ($2 = '' OR module = $2) AND ($3 = '' OR entity = $3)
		ORDER BY updated_at DESC LIMIT 200`, owner, strings.TrimSpace(module), strings.TrimSpace(entity))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FormDraft{}
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SaveFormDraft creates a draft, or updates one the owner already has. An id
// that is someone else's is not found.
func (s *Store) SaveFormDraft(ctx context.Context, owner string, in FormDraftInput) (FormDraft, error) {
	owner = strings.TrimSpace(owner)
	module, entity := strings.TrimSpace(in.Module), strings.TrimSpace(in.Entity)
	if owner == "" || module == "" || entity == "" {
		return FormDraft{}, ErrBadInput
	}
	data := in.Data
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	if !json.Valid(data) || len(data) > MaxFormDraftBytes {
		return FormDraft{}, ErrBadInput
	}
	title := strings.TrimSpace(in.Title)
	if in.ID != nil {
		d, err := scanDraft(s.pool.QueryRow(ctx, `UPDATE erp_form_drafts SET
			  module = $3, entity = $4, source_record_id = $5, title = $6, data = $7::jsonb, updated_at = NOW()
			WHERE id = $1 AND owner = $2
			RETURNING `+draftColumns, *in.ID, owner, module, entity, strings.TrimSpace(in.SourceRecordID), title, []byte(data)))
		if errors.Is(err, pgx.ErrNoRows) {
			return FormDraft{}, ErrNotFound
		}
		return d, err
	}
	return scanDraft(s.pool.QueryRow(ctx, `INSERT INTO erp_form_drafts
		  (owner, module, entity, source_record_id, title, data)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)
		RETURNING `+draftColumns, owner, module, entity, strings.TrimSpace(in.SourceRecordID), title, []byte(data)))
}

// DeleteFormDraft removes one of the owner's drafts.
func (s *Store) DeleteFormDraft(ctx context.Context, owner string, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM erp_form_drafts WHERE id = $1 AND owner = $2`, id, strings.TrimSpace(owner))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
