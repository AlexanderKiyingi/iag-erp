package handlers

/*
The change trail: who changed what in HR, written by this service.

The HR app's Audit trail was written by each browser after its own save. A
save that failed left no row, a member of staff (who could not write the
trail) left none at all, and any browser could write a row that said anything.
This middleware records every change that succeeds here, for everyone, after
the handler has answered; the Audit trail page reads it back from
GET /audit-trail (erp.view_hr_records). Rows are never edited.

What a row names is read from the answer the handler gave (its reference,
number, code or name) and never a database id. A failure to write a row is
logged and does not change the answer: the change itself has already been
made, and refusing it now would not undo it.
*/

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
)

// trailBodyLimit is how much of an answer is kept to name the record.
const trailBodyLimit = 64 << 10

// Routes that take a POST but change nothing in HR.
var trailSkip = map[string]bool{
	"/api/v1/me/punch-check": true,
	"/api/v1/me/app-changes": true,
	// Other apps' settings go on their own app's history.
	"/api/v1/app-settings/:name": true,
	// Internal audit keeps its own trail (store/audit.go).
	"/api/v1/audit/:module":     true,
	"/api/v1/audit/:module/:id": true,
}

/*
Kinds of module-store row that are not changes anybody made.

The HR app keeps the error reports people ran into (audit-log) in the module
store, so each one was a POST here and read on the trail as "Created
documents: Not saved". Its older browser-written history and deleted-records
rows describe a change; the change itself is already on the trail.
*/
var trailSkipKinds = map[string]bool{
	"audit-log":       true,
	"history":         true,
	"deleted-records": true,
}

// moduleRecordKind is the app's entity marker on a module-store answer.
func moduleRecordKind(body []byte) string {
	var m map[string]any
	if json.Unmarshal(bytes.TrimSpace(body), &m) != nil {
		return ""
	}
	kind, _ := m["_entity"].(string)
	return strings.TrimSpace(kind)
}

type trailWriter struct {
	gin.ResponseWriter
	buf bytes.Buffer
}

func (w *trailWriter) Write(b []byte) (int, error) {
	if room := trailBodyLimit - w.buf.Len(); room > 0 {
		if len(b) <= room {
			w.buf.Write(b)
		} else {
			w.buf.Write(b[:room])
		}
	}
	return w.ResponseWriter.Write(b)
}

func (w *trailWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func isChange(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// changeTrail is the middleware. It goes on the authenticated /api/v1 group.
func (a *API) changeTrail() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isChange(c.Request.Method) || a.Store == nil {
			c.Next()
			return
		}
		w := &trailWriter{ResponseWriter: c.Writer}
		c.Writer = w
		c.Next()

		route := c.FullPath()
		status := c.Writer.Status()
		if route == "" || trailSkip[route] || status < 200 || status >= 300 {
			return
		}
		area := trailArea(c, route)
		if strings.HasPrefix(route, "/api/v1/hr/:module") {
			kind := moduleRecordKind(w.buf.Bytes())
			if trailSkipKinds[kind] {
				return
			}
			if kind != "" {
				area = humanWord(kind)
			}
		}
		name, email := callerLabel(c)
		entry := store.ChangeTrailEntry{
			UserName:    name,
			UserEmail:   email,
			Action:      trailAction(c.Request.Method, routeWithVerb(c, route)),
			Area:        area,
			RecordLabel: trailLabel(w.buf.Bytes()),
			Method:      c.Request.Method,
			Route:       route,
			StatusCode:  status,
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 3*time.Second)
		defer cancel()
		if no, err := a.signerEmployeeNo(c); err == nil {
			entry.EmployeeNo = no
		}
		if err := a.Store.RecordChange(ctx, entry); err != nil {
			log.Printf("change trail: %s %s by %s not recorded: %v", entry.Method, route, name, err)
		}
	}
}

var paramSegment = regexp.MustCompile(`^:`)

// segments are the route's fixed words after /api/v1, parameters dropped.
func segments(route string) (words []string, endsInParam bool) {
	route = strings.TrimPrefix(route, "/api/v1")
	parts := strings.Split(strings.Trim(route, "/"), "/")
	for i, p := range parts {
		if paramSegment.MatchString(p) || strings.HasPrefix(p, "*") {
			endsInParam = i == len(parts)-1
			continue
		}
		words = append(words, p)
	}
	return words, endsInParam
}

func humanWord(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "-", " "), "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// routeWithVerb puts the request's own step in place of a route that ends in
// one as a parameter (/staff-requests/:id/:action), so the trail says
// "Withdraw" rather than ":action".
func routeWithVerb(c *gin.Context, route string) string {
	i := strings.LastIndex(route, "/:")
	if i < 0 || strings.Contains(route[i+2:], "/") {
		return route
	}
	name := route[i+2:]
	if name == "id" || strings.HasSuffix(name, "_id") || strings.HasSuffix(name, "_no") {
		return route
	}
	if v := strings.TrimSpace(c.Param(name)); v != "" {
		return route[:i+1] + v
	}
	return route
}

// trailAction says what was done: created, updated, deleted, or the route's
// own verb (approve, cancel, sign, clock in …).
func trailAction(method, route string) string {
	switch method {
	case http.MethodPut, http.MethodPatch:
		return "Updated"
	case http.MethodDelete:
		return "Deleted"
	}
	if strings.HasSuffix(route, "/import") {
		return "Imported"
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(route, "/api/v1"), "/"), "/")
	// POST /things/:id/<verb> is the verb; POST /things is a create.
	if n := len(parts); n >= 3 && strings.HasPrefix(parts[n-2], ":") {
		return humanWord(parts[n-1])
	}
	if n := len(parts); n >= 2 && parts[0] == "me" {
		last := parts[n-1]
		switch last {
		case "clock-in", "clock-out", "punch-attempts":
			return humanWord(last)
		}
	}
	return "Created"
}

// trailArea is the kind of record, in words: "Leave requests", "Documents".
func trailArea(c *gin.Context, route string) string {
	if strings.HasPrefix(route, "/api/v1/hr/:module") {
		return humanWord(c.Param("module"))
	}
	words, _ := segments(route)
	if len(words) == 0 {
		return ""
	}
	own := words[0] == "me"
	if own {
		words = words[1:]
	}
	area := ""
	if len(words) > 0 {
		area = humanWord(words[0])
	}
	if own {
		if area == "" {
			return "Own record"
		}
		return area + " (own)"
	}
	return area
}

// trailLabel names the record from the handler's answer, never by its id.
func trailLabel(body []byte) string {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	// Answers that wrap the record: {"attendance": {...}}, {"item": {...}}.
	for _, k := range []string{"item", "attendance", "request", "record"} {
		if inner, ok := m[k].(map[string]any); ok {
			if l := labelOf(inner); l != "" {
				return l
			}
		}
	}
	return labelOf(m)
}

func labelOf(m map[string]any) string {
	str := func(k string) string {
		v, ok := m[k]
		if !ok || v == nil {
			return ""
		}
		s, ok := v.(string)
		if !ok {
			return ""
		}
		s = strings.TrimSpace(s)
		if _, err := uuid.Parse(s); err == nil {
			return ""
		}
		return s
	}
	for _, k := range []string{"reference", "number", "request_no", "code", "title", "filename"} {
		if s := str(k); s != "" {
			return s
		}
	}
	person := strings.TrimSpace(str("first_name") + " " + str("last_name"))
	if person == "" {
		person = str("employee_name")
	}
	if no := str("employee_no"); no != "" {
		if person != "" {
			return person + " (" + no + ")"
		}
		return no
	}
	if person != "" {
		return person
	}
	return str("name")
}

// ListChangeTrail is the Audit trail page's read (erp.view_hr_records).
func (a *API) ListChangeTrail(c *gin.Context) {
	items, err := a.Store.ListChangeTrail(c.Request.Context(), store.ListChangeTrailFilter{
		Search: c.Query("q"),
		From:   c.Query("from"),
		To:     c.Query("to"),
		Limit:  queryInt(c, "limit", 200),
		Offset: queryInt(c, "offset", 0),
	})
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}
