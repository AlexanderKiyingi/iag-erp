package handlers

import (
	"reflect"
	"testing"
)

func TestOtherAppsKeepTheirSettings(t *testing.T) {
	d := newDesks(t)
	const pm = "iag-project-manager"
	admin, setting := []string{"pm.admin"}, "/app-settings/footers"
	d.asApp(200, pm, "hr", admin, "PUT", setting, m{"value": []string{"start " + d.prefix}})
	before := d.asApp(200, pm, "staff", nil, "GET", setting, nil)
	rev, _ := before["revision"].(string)
	if rev == "" || !reflect.DeepEqual(before["data"], []any{"start " + d.prefix}) {
		t.Fatalf("not read back by staff: %v", before)
	}

	// Only this app's administrators write, whatever else they administer.
	for _, perms := range [][]string{{"pm.view"}, {"erp.change_hr_records"}} {
		d.asApp(403, pm, "staff", perms, "PUT", setting, m{"value": []string{"x"}})
	}
	next := d.asApp(200, pm, "hr", admin, "PUT", setting, m{"value": []string{"second"}, "expectedRevision": rev})
	if next["revision"] == rev {
		t.Fatal("the revision did not move")
	}
	for _, stale := range []string{rev, "0", "junk"} {
		clash := d.asApp(409, pm, "hr", admin, "PUT", setting, m{"value": []string{"late"}, "expectedRevision": stale})
		if clash["code"] != "REVISION_CONFLICT" || clash["revision"] != next["revision"] || !reflect.DeepEqual(clash["data"], []any{"second"}) {
			t.Fatalf("stale %q: %v", stale, clash)
		}
	}
	all := d.asApp(200, pm, "staff", nil, "GET", "/app-settings", nil)["data"].(map[string]any)
	if !reflect.DeepEqual(all["footers"], []any{"second"}) {
		t.Fatalf("list: %v", all)
	}

	// The HR app's own settings are a different store.
	hr := d.asApp(200, "iag-hr", "staff", nil, "GET", "/hr-settings/app/footers", nil)
	if reflect.DeepEqual(hr["data"], []any{"second"}) {
		t.Fatal("Project Manager's setting reached the HR app")
	}
	d.asApp(404, "iag-hr", "hr", admin, "GET", "/app-settings", nil)
	d.asApp(404, pm, "hr", admin, "PUT", "/app-settings/email-settings", m{"value": m{"password": "x"}})
	d.asApp(404, pm, "hr", admin, "GET", "/app-settings/users", nil)

	// It is on the app's history, by person, without its value.
	items := d.asApp(200, pm, "hr", []string{"erp.admin.read"}, "GET", "/app-changes?module=Settings&user="+d.no("hr"), nil)["items"].([]any)
	if len(items) != 2 || items[0].(m)["record_label"] != "Footers" || items[0].(m)["details"] != "" {
		t.Fatalf("history: %v", items)
	}
}
