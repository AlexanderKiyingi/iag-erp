package handlers

import (
	"strings"
	"testing"
)

func TestInternalAuditRegisters(t *testing.T) {
	d := newDesks(t)
	manage, view := []string{"auditing.manage"}, []string{"auditing.view"}
	call := func(want int, who string, perms []string, method, path string, body any) map[string]any {
		return d.asApp(want, "iag-auditor", who, perms, method, "/audit/"+path, body)
	}
	tag := d.prefix

	// Nobody without the permissions reads or writes; a viewer reads only.
	call(403, "staff", nil, "GET", "engagements", nil)
	call(403, "staff", view, "POST", "engagements", m{"name": "x"})
	call(404, "staff", manage, "GET", "nothing", nil)

	// Required fields and choices are checked, with words the person can act on.
	bad := call(400, "staff", manage, "POST", "engagements", m{"name": "Stores " + tag, "risk": "Severe"})
	if !strings.Contains(bad["error"].(string), "Risk must be one of") {
		t.Fatalf("risk error = %v", bad["error"])
	}
	call(400, "staff", manage, "POST", "engagements", m{"name": "Stores " + tag, "risk": "High", "startDate": "2027-03-01", "endDate": "2027-02-01"})

	// A code is made by the service; a typed one is not used.
	eng := call(201, "staff", manage, "POST", "engagements", m{"name": "Stores " + tag, "code": "MINE", "auditee": "Stores", "risk": "high", "objective": "Stock is complete"})
	if eng["code"] == "MINE" || !strings.HasPrefix(eng["code"].(string), "ENG-") || eng["status"] != "Planned" || eng["risk"] != "High" {
		t.Fatalf("engagement = %v", eng)
	}
	engID := eng["id"].(string)

	// Links by code or by name; an unknown one is refused.
	call(400, "staff", manage, "POST", "workpapers", m{"name": "Count sheet", "engagement": "No such engagement"})
	wp := call(201, "staff", manage, "POST", "workpapers", m{"name": "Count " + tag, "engagement": eng["code"], "preparer": "Ann", "date": "2027-01-15"})
	if wp["engagement"] != "Stores "+tag || wp["engagementCode"] != eng["code"] || wp["date"] != "2027-01-15" {
		t.Fatalf("workpaper = %v", wp)
	}
	wpID := wp["id"].(string)
	files := `[{"name":"count.pdf","storageId":"abc"}]`
	withFile := call(200, "staff", manage, "PATCH", "workpapers/"+wpID, m{"attachments": files})
	if withFile["attachments"] != files {
		t.Fatalf("attachments = %v", withFile["attachments"])
	}
	prog := call(201, "staff", manage, "POST", "audit-programs", m{"name": "Count bins", "engagement": "Stores " + tag, "procedure": "Count 20 bins"})
	if prog["status"] != "Not started" {
		t.Fatalf("program = %v", prog)
	}
	call(400, "staff", manage, "POST", "audit-programs", m{"name": "Count bins", "engagement": eng["code"], "procedure": "p", "control": "Unknown control"})

	// The reviewer is not the preparer, and a reviewed paper needs a reviewer.
	call(400, "staff", manage, "PATCH", "workpapers/"+wpID, m{"reviewer": "ann"})
	call(400, "staff", manage, "PATCH", "workpapers/"+wpID, m{"status": "Reviewed"})
	call(200, "staff", manage, "PATCH", "workpapers/"+wpID, m{"reviewer": "Ben", "status": "Reviewed"})

	// A Final workpaper is not edited; it is reopened with a reason.
	call(200, "staff", manage, "PATCH", "workpapers/"+wpID, m{"status": "Final"})
	locked := call(409, "staff", manage, "PATCH", "workpapers/"+wpID, m{"notes": "late change"})
	if !strings.Contains(locked["error"].(string), "Reopen it with a reason") {
		t.Fatalf("locked error = %v", locked["error"])
	}
	call(409, "staff", manage, "PATCH", "workpapers/"+wpID, m{"status": "Prepared"})
	call(409, "staff", manage, "PATCH", "workpapers/"+wpID, m{"status": "Prepared", "notes": "also this", "reopenReason": "new evidence"})
	// Sending it back unchanged is not an edit.
	call(200, "staff", manage, "PATCH", "workpapers/"+wpID, m{"name": "Count " + tag, "status": "Final", "engagement": eng["code"]})
	call(200, "staff", manage, "PATCH", "workpapers/"+wpID, m{"status": "Prepared", "reopenReason": "new evidence"})
	call(200, "staff", manage, "PATCH", "workpapers/"+wpID, m{"notes": "updated conclusion"})

	// Finding → recommendation → follow-up, and Overdue is read from the date.
	fnd := call(201, "staff", manage, "POST", "findings", m{"name": "Bins unlabelled " + tag, "engagement": eng["code"], "severity": "High", "condition": "20% unlabelled"})
	rec := call(201, "staff", manage, "POST", "recommendations", m{"name": "Label bins " + tag, "finding": fnd["code"], "owner": "Stores lead", "priority": "High", "action": "Label all", "dueDate": day(-3)})
	if rec["status"] != "Overdue" || rec["finding"] != "Bins unlabelled "+tag {
		t.Fatalf("recommendation = %v", rec)
	}
	recID := rec["id"].(string)
	call(400, "staff", manage, "POST", "recommendations", m{"name": "Typed " + tag, "finding": fnd["code"], "owner": "x", "priority": "Low", "action": "a", "status": "Overdue"})
	var stored string
	if err := d.pool.QueryRow(d.ctx, `SELECT status FROM erp_audit_recommendations WHERE id = $1`, recID).Scan(&stored); err != nil || stored != "Open" {
		t.Fatalf("stored status = %q, %v; Overdue must not be stored", stored, err)
	}
	over := call(200, "staff", view, "GET", "recommendations?status=Overdue&q="+tag, nil)
	if over["total"].(float64) != 1 {
		t.Fatalf("overdue list = %v", over)
	}
	// Saving the row as shown keeps it open; a later due date clears Overdue.
	call(400, "staff", manage, "PATCH", "recommendations/"+recID+"x", m{})
	kept := call(200, "staff", manage, "PATCH", "recommendations/"+recID, m{"status": "Overdue", "dueDate": day(10)})
	call(400, "staff", manage, "PATCH", "recommendations/"+recID, m{"status": "Overdue"})
	if kept["status"] != "Open" {
		t.Fatalf("after new due date = %v", kept["status"])
	}
	fu := call(201, "staff", manage, "POST", "audit-follow-ups", m{"name": "Recheck labels", "recommendation": rec["code"]})
	if fu["status"] != "Scheduled" || fu["result"] != "Open" || fu["recommendation"] != "Label bins "+tag {
		t.Fatalf("follow-up = %v", fu)
	}

	// Search, filter by link and paging.
	if got := call(200, "staff", view, "GET", "findings?q="+tag+"&engagement="+eng["code"].(string), nil); got["total"].(float64) != 1 {
		t.Fatalf("findings = %v", got)
	}
	call(200, "staff", view, "GET", "findings?engagement=Nothing+here", nil)
	if got := call(200, "staff", view, "GET", "engagements?limit=1", nil); len(got["items"].([]any)) != 1 || got["limit"].(float64) != 1 {
		t.Fatalf("paging = %v", got)
	}

	// A Closed engagement is not edited either.
	call(200, "staff", manage, "PATCH", "engagements/"+engID, m{"status": "Closed"})
	call(409, "staff", manage, "PATCH", "engagements/"+engID, m{"lead": "Someone"})
	call(200, "staff", manage, "PATCH", "engagements/"+engID, m{"status": "Review", "reopenReason": "Management asked for a recount"})

	// The trail keeps who did what, including the reason, and is append-only.
	hist := call(200, "staff", view, "GET", "engagements/"+engID+"/history", nil)["items"].([]any)
	if len(hist) != 3 || hist[0].(m)["action"] != "Created" || hist[1].(m)["action"] != "Updated" || hist[2].(m)["action"] != "Reopened" || hist[2].(m)["reason"] != "Management asked for a recount" {
		t.Fatalf("trail = %v", hist)
	}
	wpHist := call(200, "staff", view, "GET", "workpapers/"+wpID+"/history", nil)["items"].([]any)
	if ch := wpHist[1].(m)["changes"].(m)["attachments"].(m); ch["to"] != "1 file(s)" {
		t.Fatalf("the trail copied the files: %v", ch)
	}
	if hist[2].(m)["userEmail"] == "" {
		t.Fatalf("trail names nobody: %v", hist[2])
	}
	for _, q := range []string{`UPDATE erp_audit_trail SET reason = 'x' WHERE record_id = $1`, `DELETE FROM erp_audit_trail WHERE record_id = $1`} {
		if _, err := d.pool.Exec(d.ctx, q, engID); err == nil {
			t.Fatalf("the trail accepted: %s", q)
		}
	}
	// The HR change trail does not carry audit records.
	var n int
	_ = d.pool.QueryRow(d.ctx, `SELECT count(*) FROM erp_change_trail WHERE route LIKE '/api/v1/audit/%'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d audit changes leaked into the HR trail", n)
	}
	call(404, "staff", manage, "PATCH", "engagements/00000000-0000-0000-0000-000000000000", m{"lead": "x"})

}
