package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Settings of the other IAG apps, each app's kept apart. The HR app's own are
// in app_settings.go.

// perAppSettingNames are what an app may keep here besides the names the HR
// app has. Users, roles and sessions belong to auth, personal preferences stay
// in the browser, and mail server details hold a password every reader would
// see.
var perAppSettingNames = map[string]bool{
	"business-records":  true,
	"claim-payers":      true,
	"control-accounts":  true,
	"customer-portals":  true,
	"document-template": true,
	"payment-rules":     true,
	// Report layouts people saved in the Production app, shared by its users.
	"production-report-templates": true,
	"receipt-rules":               true,
	"recurring-templates":         true,
	"supplier-categories":         true,
	"tax-codes":                   true,
}

// IsPerAppSettingName reports whether another app may keep this setting here.
func IsPerAppSettingName(name string) bool {
	return perAppSettingNames[name] || IsAppSettingName(name)
}

// ListPerAppSettings returns every setting an app has stored, by name.
func (s *Store) ListPerAppSettings(ctx context.Context, app string) (map[string]json.RawMessage, error) {
	rows, err := s.pool.Query(ctx, `SELECT name, value FROM erp_app_settings_per_app WHERE app = $1`, app)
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
		out[name] = value
	}
	return out, rows.Err()
}

// GetPerAppSetting returns one setting; one never saved has no value and
// revision 0.
func (s *Store) GetPerAppSetting(ctx context.Context, app, name string) (AppSetting, error) {
	out := AppSetting{Name: name}
	if !IsPerAppSettingName(name) {
		return out, ErrNotFound
	}
	var value []byte
	err := s.pool.QueryRow(ctx, `SELECT value, revision FROM erp_app_settings_per_app WHERE app = $1 AND name = $2`, app, name).
		Scan(&value, &out.Revision)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	out.Value = value
	return out, nil
}

// PutPerAppSetting saves a setting. With expected set the write only lands on
// that revision; otherwise ErrRevisionConflict comes back with the setting as
// it now stands.
func (s *Store) PutPerAppSetting(ctx context.Context, app, name string, value json.RawMessage, expected, by string) (AppSetting, error) {
	out := AppSetting{Name: name}
	if !IsPerAppSettingName(name) {
		return out, ErrNotFound
	}
	if len(value) == 0 || !json.Valid(value) || len(value) > MaxAppSettingBytes {
		return out, ErrBadInput
	}
	// One statement, so two saves cannot both land on the same revision. A
	// revision this service never gave matches no row, which is a conflict.
	want := strings.TrimSpace(expected)
	revision := int64(0)
	if want != "" {
		n, err := strconv.ParseInt(want, 10, 64)
		if err != nil || n < 1 {
			n = -1
		}
		revision = n
	}
	var stored []byte
	var err error
	if want == "" {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO erp_app_settings_per_app AS t (app, name, value, updated_by)
			VALUES ($1, $2, $3::jsonb, $4)
			ON CONFLICT (app, name) DO UPDATE SET
			  value = EXCLUDED.value, revision = t.revision + 1, updated_by = EXCLUDED.updated_by, updated_at = NOW()
			RETURNING value, revision`, app, name, []byte(value), by).Scan(&stored, &out.Revision)
	} else {
		err = s.pool.QueryRow(ctx, `
			UPDATE erp_app_settings_per_app SET value = $3::jsonb, revision = revision + 1, updated_by = $4, updated_at = NOW()
			WHERE app = $1 AND name = $2 AND revision = $5
			RETURNING value, revision`, app, name, []byte(value), by, revision).Scan(&stored, &out.Revision)
		if errors.Is(err, pgx.ErrNoRows) {
			now, gerr := s.GetPerAppSetting(ctx, app, name)
			if gerr != nil {
				return out, gerr
			}
			return now, ErrRevisionConflict
		}
	}
	if err != nil {
		return out, err
	}
	out.Value = stored
	return out, nil
}
