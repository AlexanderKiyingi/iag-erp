package handlers

/*
A member of staff's own documents.

The attachment routes need erp.view_hr_records, which ordinary staff do not
hold, so the HR app's Documents page refused them outright. These routes give
each person the files that are theirs: those on their own staff record, those
they uploaded, and those HR published to all staff (the handbook, a policy).
The disciplinary-case rule of the attachment routes still applies, with no case
access: a case file is not somebody's document because it names them.

HR publishes or withdraws a file with PATCH /attachments/:id.
*/

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// MyDocuments lists the caller's own documents, without their bytes.
func (a *API) MyDocuments(c *gin.Context) {
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	items, err := a.Store.ListMyDocuments(c.Request.Context(), no)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// DownloadMyDocument serves one of the caller's own documents. Any other file
// answers 404, as if it did not exist.
func (a *API) DownloadMyDocument(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	no, ok := a.meEmployeeNo(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	mine, err := a.Store.IsMyDocument(ctx, id, no)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	if !mine {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	file, err := a.Store.GetAttachment(ctx, id)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	// As the attachment route does: always a download, never rendered here.
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", file.Filename))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, file.MIME, file.Content)
}

// PublishAttachment puts a file among every member of staff's documents, or
// takes it out (erp.change_hr_records).
func (a *API) PublishAttachment(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var body struct {
		PublishedToStaff *bool `json:"published_to_staff"`
	}
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.PublishedToStaff == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "published_to_staff is required"})
		return
	}
	if !a.requireFile(c, id, permChangeCases) {
		return
	}
	item, err := a.Store.SetAttachmentPublished(c.Request.Context(), id, *body.PublishedToStaff)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}
