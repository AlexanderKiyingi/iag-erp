package store

import (
	"context"
	"encoding/json"
)

// HRChanges is the HR desks' trail in words: who did what, newest first,
// read from the records the desks already keep (each carries who acted), so
// nothing has to remember to write a second log.
//
// Case lines (suspensions, dismissals) only reach someone who may see cases.
// Money and medical outcomes are never in the words: a voucher says it was
// paid, a medical check says it was recorded.
func (s *Store) HRChanges(ctx context.Context, cases bool, limit int) (json.RawMessage, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	return jsonRows(ctx, s.pool, `
		WITH ch AS (
		  SELECT ev.created_at AS at, ev.actor_employee_no AS actor,
		         r.request_no || ' (' || r.kind || ', ' || COALESCE(NULLIF(trim(se.first_name || ' ' || se.last_name), ''), r.request_no) || '): '
		           || CASE WHEN ev.from_stage = '' THEN 'asked' ELSE ev.action || ', now ' || replace(ev.to_stage, '_', ' ') END AS change
		    FROM erp_staff_request_events ev JOIN erp_staff_requests r ON r.id = ev.request_id
		    LEFT JOIN erp_employees se ON se.id = r.employee_id
		  UNION ALL
		  SELECT ee.created_at, ee.actor_employee_no,
		         CASE ee.action WHEN 'confirmed' THEN 'Confirmed ' WHEN 'probation_extended' THEN 'Extended probation for '
		           WHEN 'renewed' THEN 'Renewed the contract of '
		           WHEN 'exit_set' THEN CASE WHEN ee.note = 'Cancelled' THEN 'Cancelled the planned exit of ' ELSE 'Set a last day for ' END
		           ELSE 'Marked as left: ' END
		           || trim(e.first_name || ' ' || e.last_name) || CASE WHEN ee.to_value <> '' THEN ' (' || ee.to_value || ')' ELSE '' END
		    FROM erp_employment_events ee JOIN erp_employees e ON e.id = ee.employee_id
		  UNION ALL
		  SELECT w.published_at, w.published_by_employee_no, 'Published the shift roster for the week of ' || to_char(w.week_start, 'DD Mon YYYY')
		    FROM erp_roster_weeks w
		  UNION ALL
		  SELECT v.created_at, v.paid_by_employee_no, 'Paid voucher ' || v.voucher_no || ' by ' || replace(v.method, '_', ' ')
		    FROM erp_payment_vouchers v
		  UNION ALL
		  SELECT sp.created_at, sp.set_by_employee_no, 'Suspended ' || trim(e.first_name || ' ' || e.last_name)
		           || ' from ' || to_char(sp.starts_on, 'DD Mon') || ' to ' || to_char(sp.ends_on, 'DD Mon YYYY')
		    FROM erp_suspensions sp JOIN erp_employees e ON e.id = sp.employee_id WHERE $1
		  UNION ALL
		  SELECT d.created_at, d.proposed_by_employee_no, 'Proposed dismissing ' || trim(e.first_name || ' ' || e.last_name)
		    FROM erp_dismissals d JOIN erp_disciplinary_cases c ON c.id = d.case_id JOIN erp_employees e ON e.id = c.employee_id WHERE $1
		  UNION ALL
		  SELECT d.updated_at, d.decided_by_employee_no,
		         CASE d.status WHEN 'approved' THEN 'Approved dismissing ' ELSE 'Sent back the dismissal of ' END || trim(e.first_name || ' ' || e.last_name)
		    FROM erp_dismissals d JOIN erp_disciplinary_cases c ON c.id = d.case_id JOIN erp_employees e ON e.id = c.employee_id
		   WHERE $1 AND d.status <> 'proposed'
		  UNION ALL
		  SELECT i.updated_at, i.closed_by_employee_no, 'Closed incident ' || i.incident_no
		    FROM erp_safety_incidents i WHERE i.status = 'closed'
		  UNION ALL
		  SELECT m.created_at, m.recorded_by_employee_no, 'Recorded a medical check for ' || trim(e.first_name || ' ' || e.last_name)
		    FROM erp_medical_checks m JOIN erp_employees e ON e.id = m.employee_id
		  UNION ALL
		  SELECT sc.created_at, sc.proposed_by_employee_no, 'Proposed a change to the '
		           || CASE sc.kind WHEN 'limits' THEN 'approval limits' ELSE 'allowance rates' END || ' (' || sc.change_no || ')'
		    FROM erp_hr_setting_changes sc
		  UNION ALL
		  SELECT sc.decided_at, sc.decided_by_employee_no,
		         CASE sc.status WHEN 'approved' THEN 'Confirmed ' WHEN 'rejected' THEN 'Sent back ' ELSE 'Withdrew ' END
		           || 'the change to the ' || CASE sc.kind WHEN 'limits' THEN 'approval limits' ELSE 'allowance rates' END || ' (' || sc.change_no || ')'
		    FROM erp_hr_setting_changes sc WHERE sc.status <> 'pending' AND sc.decided_by_employee_no <> ''
		  UNION ALL
		  SELECT cw.updated_at, cw.extended_by_employee_no, 'Extended casual worker ' || cw.name || ' to ' || to_char(cw.extended_until, 'DD Mon YYYY')
		    FROM erp_casual_workers cw WHERE cw.extended_until IS NOT NULL AND cw.extended_by_employee_no <> ''
		  UNION ALL
		  SELECT ii.issued_on::timestamptz, ii.issued_by_employee_no, 'Issued ' || it.name || ' (' || it.tag || ') to ' || trim(e.first_name || ' ' || e.last_name)
		    FROM erp_staff_item_issues ii JOIN erp_staff_items it ON it.id = ii.item_id JOIN erp_employees e ON e.id = ii.employee_id
		)
		SELECT ch.at, COALESCE(NULLIF(trim(a.first_name || ' ' || a.last_name), ''), 'The system') AS by,
		       COALESCE(a.job_title, '') AS by_role, ch.change
		  FROM ch LEFT JOIN erp_employees a ON a.employee_no = NULLIF(ch.actor, '')
		 ORDER BY ch.at DESC LIMIT $2`, cases, limit)
}
