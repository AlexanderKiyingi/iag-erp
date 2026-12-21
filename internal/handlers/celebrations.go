package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
)

// Holidays and celebrations (migration 032).

// ListHolidays is the calendar; ?year= limits it to one year.
func (a *API) ListHolidays(c *gin.Context) {
	year, _ := strconv.Atoi(c.Query("year"))
	limit, _ := strconv.Atoi(c.Query("limit"))
	offset, _ := strconv.Atoi(c.Query("offset"))
	items, err := a.Store.ListHolidays(c.Request.Context(), year, limit, offset)
	answerItems(c, items, err)
}

func (a *API) CreateHoliday(c *gin.Context) {
	var body store.HolidayInput
	if !bind(c, &body) {
		return
	}
	item, err := a.Store.SaveHoliday(c.Request.Context(), nil, body)
	answer(c, item, err)
}

func (a *API) UpdateHoliday(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeStoreError(c, store.ErrNotFound)
		return
	}
	var body store.HolidayInput
	if !bind(c, &body) {
		return
	}
	item, err := a.Store.SaveHoliday(c.Request.Context(), &id, body)
	answer(c, item, err)
}

// DeactivateHoliday is the delete button: the holiday leaves the calendar
// and its record stays.
func (a *API) DeactivateHoliday(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		writeStoreError(c, store.ErrNotFound)
		return
	}
	if err := a.Store.DeactivateHoliday(c.Request.Context(), id); err != nil {
		writeStoreError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// CopyHolidays fills a year from the year before.
func (a *API) CopyHolidays(c *gin.Context) {
	var body struct {
		Year int `json:"year"`
	}
	if !bind(c, &body) {
		return
	}
	result, err := a.Store.CopyHolidaysToYear(c.Request.Context(), body.Year)
	answer(c, result, err)
}

func (a *API) GetCelebrationSettings(c *gin.Context) {
	item, err := a.Store.CelebrationSettings(c.Request.Context())
	answer(c, celebrationAnswer(item, a), err)
}

// celebrationAnswer adds whether email can go out at all, so the screen can
// say so instead of promising emails nobody will get.
func celebrationAnswer(item store.CelebrationSettings, a *API) gin.H {
	return gin.H{"settings": item, "email_ready": a.Notify != nil && a.Notify.Enabled(), "zone": store.CelebrationZone}
}

func (a *API) SaveCelebrationSettings(c *gin.Context) {
	if !a.requireUnrestricted(c) {
		return
	}
	actor, ok := a.requireSigner(c)
	if !ok {
		return
	}
	var body store.CelebrationSettings
	if !bind(c, &body) {
		return
	}
	item, err := a.Store.SaveCelebrationSettings(c.Request.Context(), body, actor)
	if err != nil {
		answer(c, nil, err)
		return
	}
	answer(c, celebrationAnswer(item, a), nil)
}

// SendCelebrationsNow sends today's messages without waiting for the hour.
// Nothing already sent goes again.
func (a *API) SendCelebrationsNow(c *gin.Context) {
	if !a.requireUnrestricted(c) {
		return
	}
	if _, ok := a.requireSigner(c); !ok {
		return
	}
	var mail store.Mailer
	if a.Notify != nil {
		mail = a.Notify
	}
	result, err := a.Store.SendCelebrations(c.Request.Context(), mail, time.Now(), true)
	answer(c, result, err)
}

func (a *API) ListCelebrationsSent(c *gin.Context) {
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, err := a.Store.CelebrationsSent(c.Request.Context(), limit)
	answerItems(c, items, err)
}

// RunBirthdayReminders is the old admin job, kept for whoever calls it: it now
// sends all of today's celebration messages.
func (a *API) RunBirthdayReminders(c *gin.Context) {
	var mail store.Mailer
	if a.Notify != nil {
		mail = a.Notify
	}
	result, err := a.Store.SendCelebrations(c.Request.Context(), mail, time.Now(), true)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}
