package handlers

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/store"
)

// A PATCH has to tell "not sent" from "sent blank": only the second clears.
func TestBindPatchReportsNamedKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("PATCH", "/", strings.NewReader(`{"name":"X","validity_months":"","duration_hours":"6"}`))
	var in store.PatchCourseInput
	present, err := bindPatch(c, &in)
	if err != nil {
		t.Fatal(err)
	}
	if in.Name == nil || *in.Name != "X" || in.DurationHours == nil || *in.DurationHours != 6 || in.ValidityMonths != nil {
		t.Fatalf("decoded wrong: %+v", in)
	}
	if !present["validity_months"] || !present["name"] || present["provider"] {
		t.Fatalf("present = %v", present)
	}
}
