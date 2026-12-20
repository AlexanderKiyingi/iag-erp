package handlers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-erp/backend/internal/config"
	"iag-erp/backend/internal/ctxkeys"
	"iag-erp/backend/internal/migrate"
	"iag-erp/backend/internal/store"
)

// E is the person the cases are about and also runs HR cases; M runs them too;
// O is an HR officer, who holds the HR-records grants and not the case ones.
// Record scoping is off, as it is by default.
func TestNobodyHandlesTheirOwnCase(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	api := &API{Cfg: &config.Config{}, Store: st}
	prefix := "C" + strings.ToUpper(uuid.NewString()[:8])
	for _, who := range []string{"E", "M", "O"} {
		if _, err := st.CreateEmployee(ctx, store.CreateEmployeeInput{EmployeeNo: prefix + who, FirstName: prefix + who, LastName: "Test", Email: strings.ToLower(prefix+who) + "@example.test"}); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM erp_attachments WHERE uploaded_by_employee_no LIKE $1 OR filename LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM erp_hr_module_records WHERE data->>'employee' LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM erp_disciplinary_cases WHERE employee_id IN (SELECT id FROM erp_employees WHERE employee_no LIKE $1)`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM erp_employees WHERE employee_no LIKE $1`, prefix+"%")
	}()

	gin.SetMode(gin.TestMode)
	records := []string{"erp.view_hr_records", "erp.change_hr_records"}
	cases := append([]string{permViewCases, permChangeCases}, records...)
	callers := map[string]*authclient.Claims{
		"E":        {Permissions: cases},
		"M":        {Permissions: cases},
		"O":        {Permissions: records},
		"admin":    {IsSuperuser: true},
		"stranger": {Permissions: cases},
	}
	callers["admin"].Email = strings.ToLower(prefix+"E") + "@example.test"
	for _, who := range []string{"E", "M", "O", "stranger"} {
		callers[who].Email = strings.ToLower(prefix+who) + "@example.test"
	}
	do := func(who, method, path, body string) (int, string) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("strict_rbac", true)
			c.Set(ctxkeys.UserID, uuid.New())
			c.Set(ctxkeys.Claims, callers[who])
		})
		r.GET("/cases", api.ListCases)
		r.GET("/cases/:id", api.GetCase)
		r.POST("/cases", api.OpenCase)
		r.POST("/cases/:id/advance", api.AdvanceCase)
		r.GET("/attachments", api.ListAttachments)
		r.POST("/attachments", api.UploadAttachments)
		r.GET("/attachments/:id", api.DownloadAttachment)
		r.DELETE("/attachments/:id", api.DeleteAttachment)
		old := r.Group("/hr/:module", api.oldCaseRecords())
		old.GET("", api.ListHRModuleRecords)
		old.POST("", api.CreateHRModuleRecord)
		old.GET("/:id", api.GetHRModuleRecord)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code, w.Body.String()
	}
	expect := func(what, who, method, path, body string, want int, contains string) string {
		t.Helper()
		code, got := do(who, method, path, body)
		if code != want || !strings.Contains(got, contains) {
			t.Errorf("%s: got %d %s, want %d containing %q", what, code, got, want, contains)
		}
		return got
	}

	// Opening.
	about := `{"employee_no":"` + prefix + `E","description":"SECRET allegation"}`
	expect("opening on yourself", "E", "POST", "/cases", about, 403, "self_case")
	expect("an administrator on themselves", "admin", "POST", "/cases", about, 403, "self_case")
	expect("in another letter case", "E", "POST", "/cases", strings.ToLower(about), 403, "self_case")
	expect("with no staff record", "stranger", "POST", "/cases", about, 403, "employee_link_required")
	var opened store.DisciplinaryCase
	if err := json.Unmarshal([]byte(expect("opening on someone else", "M", "POST", "/cases", about, 201, "reported")), &opened); err != nil || opened.ID == uuid.Nil {
		t.Fatalf("no case opened: %v", err)
	}
	one, advance := "/cases/"+opened.ID.String(), "/cases/"+opened.ID.String()+"/advance"

	// Files, one uploaded against the case and one while its form was open.
	upload := func(record string) string {
		return `{"module":"payroll","entity":"disciplinary-cases","recordId":"` + record + `","files":[{"name":"` + prefix + `.txt","mime":"text/plain","dataUrl":"data:text/plain;base64,aGk="}]}`
	}
	expect("an officer adding a file", "O", "POST", "/attachments", upload(opened.ID.String()), 403, permChangeCases)
	expect("the person adding a file", "E", "POST", "/attachments", upload(opened.ID.String()), 403, "self_case")
	expect("a disguised owner", "O", "POST", "/attachments", strings.Replace(upload(opened.ID.String()), "disciplinary-cases", "employees", 1), 403, permChangeCases)
	expect("HR adding a file", "M", "POST", "/attachments", upload(opened.ID.String()), 201, "")
	expect("a file before saving", "M", "POST", "/attachments", upload("pending-1"), 201, "")
	var attached, loose uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM erp_attachments WHERE owner_record_id = $1`, opened.ID.String()).Scan(&attached); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM erp_attachments WHERE filename = $1 AND owner_record_id = 'pending-1'`, prefix+".txt").Scan(&loose); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE erp_disciplinary_cases SET description = description || ' Documents: ' || $2 WHERE id = $1`, opened.ID, loose.String()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{attached, loose} {
		for _, who := range []string{"O", "E", "admin", "stranger"} {
			expect(who+" reading a case file", who, "GET", "/attachments/"+id.String(), "", 404, "")
			expect(who+" deleting a case file", who, "DELETE", "/attachments/"+id.String(), "", 404, "")
			if _, list := do(who, "GET", "/attachments", ""); strings.Contains(list, id.String()) {
				t.Errorf("%s sees a case file in the list", who)
			}
		}
		expect("HR reading a case file", "M", "GET", "/attachments/"+id.String(), "", 200, "hi")
	}
	ordinary, err := st.CreateAttachment(ctx, store.CreateAttachmentInput{OwnerModule: "payroll", OwnerEntity: "employees", OwnerRecordID: "x", Filename: prefix + "-cv.txt", MIME: "text/plain", Content: []byte("cv")})
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"O", "E", "stranger"} {
		expect(who+" reading an ordinary file", who, "GET", "/attachments/"+ordinary.ID.String(), "", 200, "cv")
	}

	// Before they are told, the case does not exist for them.
	hidden := func(when string) {
		t.Helper()
		for _, who := range []string{"E", "admin"} {
			expect(when+": "+who+" opening it", who, "GET", one, "", 404, "")
			if _, list := do(who, "GET", "/cases?employee_no="+prefix+"E", ""); strings.Contains(list, opened.CaseNo) {
				t.Errorf("%s: %s sees it listed", when, who)
			}
		}
	}
	hidden("reported")
	expect("HR reading it", "M", "GET", one, "", 200, "SECRET")
	expect("with no staff record", "stranger", "GET", "/cases", "", 403, "employee_link_required")
	expect("moving your own", "E", "POST", advance, `{"to":"under_investigation"}`, 403, "self_case")
	expect("an administrator moving theirs", "admin", "POST", advance, `{"to":"dismissed"}`, 403, "self_case")
	for _, inv := range []string{prefix + "E", strings.ToLower(prefix + "e"), prefix + "E Test"} {
		expect("investigated by the person", "M", "POST", advance, `{"to":"under_investigation","investigator_employee_no":"`+inv+`"}`, 409, "subject_investigates")
	}
	expect("investigating", "M", "POST", advance, `{"to":"under_investigation","investigator_employee_no":"`+prefix+`M","note":"SECRET note"}`, 200, "")
	hidden("under investigation")

	// Once told, they see that and no more.
	expect("calling a hearing", "M", "POST", advance, `{"to":"hearing_scheduled","hearing_on":"2026-12-28","outcome":"final_warning","sanction_notes":"SECRET sanction","note":"SECRET note"}`, 200, "")
	for _, who := range []string{"E", "admin"} {
		_, list := do(who, "GET", "/cases?employee_no="+prefix+"E", "")
		for where, got := range map[string]string{"page": expect(who+" after notice", who, "GET", one, "", 200, "2026-12-28"), "list": list} {
			if !strings.Contains(got, opened.CaseNo) || !strings.Contains(got, `"about_you":true`) {
				t.Errorf("%s %s: their own case is missing: %s", who, where, got)
			}
			for _, secret := range []string{"SECRET", "final_warning", prefix + "M", `"events"`, loose.String()} {
				if strings.Contains(got, secret) {
					t.Errorf("%s %s shows them %q: %s", who, where, secret, got)
				}
			}
		}
	}
	expect("still not theirs to move", "E", "POST", advance, `{"to":"decided","outcome":"no_case"}`, 403, "self_case")
	expect("deciding", "M", "POST", advance, `{"to":"decided","outcome":"written_warning","note":"SECRET note"}`, 200, "")
	expect("the decision reaches them", "E", "GET", one, "", 200, "written_warning")

	// The old free-form records.
	if _, err := st.CreateHRModuleRecord(ctx, "disciplinary", store.UpsertHRModuleInput{Data: map[string]any{"employee": prefix + "E Test", "note": "OLDCASE"}}); err != nil {
		t.Fatal(err)
	}
	expect("an officer reading old cases", "O", "GET", "/hr/disciplinary", "", 403, permViewCases)
	expect("an officer, in capitals", "O", "GET", "/hr/DISCIPLINARY", "", 403, permViewCases)
	expect("HR reading old cases", "M", "GET", "/hr/disciplinary", "", 200, "OLDCASE")
	expect("writing an old case", "M", "POST", "/hr/disciplinary", `{"data":{}}`, 409, "use_disciplinary_cases")
	if _, got := do("E", "GET", "/hr/disciplinary", ""); strings.Contains(got, "OLDCASE") {
		t.Errorf("the person reads their own old case: %s", got)
	}
	expect("an officer on another module", "O", "GET", "/hr/helpdesk", "", 200, "")
}
