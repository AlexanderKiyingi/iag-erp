package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"iag-erp/backend/internal/store"
)

// Staff money is paid by Finance (decision 2026-12-21). These routes are the
// seam: Finance reads what HR handed it and says what it paid. Only Finance's
// own service sign-in reaches them (see the router).

// StaffPaymentsMode tells the HR app whether its Pay desk still pays.
func (a *API) StaffPaymentsMode(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"paid_in_finance": a.Store.StaffPaymentsInFinance()})
}

// FinancePayables is what HR has handed Finance after ?after=, oldest first.
func (a *API) FinancePayables(c *gin.Context) {
	after, err := strconv.ParseInt(c.DefaultQuery("after", "0"), 10, 64)
	if err != nil || after < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "after must be a number"})
		return
	}
	items, err := a.Store.FinancePayables(c.Request.Context(), after, queryInt(c, "limit", 200))
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "paid_in_finance": a.Store.StaffPaymentsInFinance()})
}

// RecordFinancePayment is Finance saying what one of its payments paid.
func (a *API) RecordFinancePayment(c *gin.Context) {
	var body store.FinancePaidInput
	if !bind(c, &body) {
		return
	}
	marked, err := a.Store.RecordFinancePayment(c.Request.Context(), body)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "marked": marked})
}

// PastVouchers is what HR's Pay desk paid since ?since= (a day; default the
// start of this year), for Finance to see what never reached its books.
func (a *API) PastVouchers(c *gin.Context) {
	now := time.Now().UTC()
	since := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	if raw := c.Query("since"); raw != "" {
		day, err := time.Parse("2006-01-02", raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "since must be a day, as 2026-01-01"})
			return
		}
		since = day
	}
	items, err := a.Store.PastVouchers(c.Request.Context(), since)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "since": since.Format("2006-01-02")})
}
