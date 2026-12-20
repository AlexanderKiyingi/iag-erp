package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	appmw "iag-erp/backend/internal/middleware"
	"iag-erp/backend/internal/store"
)

// Nobody handles a disciplinary case about themselves, whoever they are.
//
// This cannot lean on the record scope: that is empty whenever HR_SCOPE_ENFORCED
// is off, and for anyone with full HR access even when it is on, so the people
// who run cases were the ones it never recognised.

const (
	permViewCases   = "erp.view_disciplinary"
	permChangeCases = "erp.change_disciplinary"
)

// caseCaller is the staff number of whoever is asking about cases. A person
// whose sign-in matches no staff record is refused: there would be no telling
// whether the case is theirs. A service, or a local run without sign-in, is
// nobody and comes back empty.
func (a *API) caseCaller(c *gin.Context) (string, bool) {
	if claims, ok := appmw.PlatformClaims(c); !ok || !claims.IsUser() {
		return "", true
	}
	return a.requireSigner(c)
}

func sameStaff(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && strings.EqualFold(a, b)
}

func refuseOwnCase(c *gin.Context) {
	c.JSON(http.StatusForbidden, gin.H{
		"error": "you cannot act on a disciplinary case about yourself",
		"code":  "self_case",
	})
}

func denyPermission(c *gin.Context, code string) {
	c.JSON(http.StatusForbidden, gin.H{
		"error": "permission denied: " + code, "code": "forbidden", "required_permission": code,
	})
}

// caseFiles is which case documents the caller may reach. They need the case
// grant as well as the attachment one, and never get files about themselves.
func (a *API) caseFiles(c *gin.Context, perm string) (store.CaseFileView, bool) {
	if !appmw.AllowsPermission(c, perm) {
		return store.CaseFileView{}, true
	}
	if claims, ok := appmw.PlatformClaims(c); !ok || !claims.IsUser() {
		return store.CaseFileView{Allowed: true}, true
	}
	// Attachments are mostly not about cases, so an unmatched sign-in loses the
	// case files rather than the whole list.
	no, err := a.signerEmployeeNo(c)
	if err != nil {
		writeStoreError(c, err)
		return store.CaseFileView{}, false
	}
	return store.CaseFileView{Allowed: no != "", CallerNo: no}, true
}

// requireFile answers 404 for a case document the caller may not reach, so the
// answer does not say that it exists.
func (a *API) requireFile(c *gin.Context, id uuid.UUID, perm string) bool {
	view, ok := a.caseFiles(c, perm)
	if !ok {
		return false
	}
	reachable, err := a.Store.AttachmentReachable(c.Request.Context(), id, view)
	if err != nil {
		writeStoreError(c, err)
		return false
	}
	if !reachable {
		writeStoreError(c, store.ErrNotFound)
		return false
	}
	return true
}

func (a *API) requireCaseUpload(c *gin.Context, module, entity, recordID string) bool {
	about, err := a.Store.CaseEmployeeNo(c.Request.Context(), recordID)
	if err != nil {
		writeStoreError(c, err)
		return false
	}
	if about == "" && !store.IsCaseFile(module, entity) {
		return true
	}
	if !appmw.AllowsPermission(c, permChangeCases) {
		denyPermission(c, permChangeCases)
		return false
	}
	me, ok := a.caseCaller(c)
	if !ok {
		return false
	}
	if sameStaff(me, about) {
		refuseOwnCase(c)
		return false
	}
	return true
}

// oldCaseRecords guards the free-form "disciplinary" records kept under
// /hr/disciplinary before cases had their own table. The general HR-records
// grant let anyone holding it read and rewrite them. They can now be read with
// the case grant, and no longer written.
func (a *API) oldCaseRecords() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !strings.EqualFold(strings.TrimSpace(c.Param("module")), "disciplinary") {
			return
		}
		if c.Request.Method != http.MethodGet {
			c.AbortWithStatusJSON(http.StatusConflict, gin.H{
				"error": "disciplinary cases are kept under /disciplinary/cases", "code": "use_disciplinary_cases",
			})
			return
		}
		if !appmw.AllowsPermission(c, permViewCases) {
			denyPermission(c, permViewCases)
			c.Abort()
			return
		}
		me, ok := a.caseCaller(c)
		if !ok {
			c.Abort()
			return
		}
		if me == "" {
			return
		}
		emp, err := a.Store.GetEmployee(c.Request.Context(), me)
		if err != nil {
			writeStoreError(c, err)
			c.Abort()
			return
		}
		c.Set(hideRecordsNaming, []string{emp.EmployeeNo, emp.FirstName + " " + emp.LastName})
	}
}

const hideRecordsNaming = "erp.hide_records_naming"

// namesCaller reports whether an old case record names the person asking. Its
// fields are free text, so any mention counts.
func namesCaller(c *gin.Context, r store.HRModuleRecord) bool {
	for _, who := range c.GetStringSlice(hideRecordsNaming) {
		who = strings.ToLower(strings.TrimSpace(who))
		for _, value := range r.FrontendShape() {
			if who != "" && strings.Contains(strings.ToLower(value), who) {
				return true
			}
		}
	}
	return false
}
