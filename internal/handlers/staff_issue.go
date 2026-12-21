package handlers

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-erp/backend/internal/store"
	"iag-erp/backend/internal/warehouse"
)

// Issuing items to staff from inventory (migration 034): the store hands them
// over, HR records who holds what.

// warehouseError answers a failed store call: the store's own refusal in its
// words (409), "not connected" in words (503), anything else as a fault.
func (a *API) warehouseError(c *gin.Context, what string, err error) {
	var refusal *warehouse.Refusal
	switch {
	case errors.Is(err, warehouse.ErrNotConnected):
		c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "code": "inventory_not_connected",
			"error": "Inventory isn't connected to HR yet, so items can't be issued from it."})
	case errors.As(err, &refusal):
		c.JSON(http.StatusConflict, gin.H{"ok": false, "error": refusal.Message})
	default:
		log.Printf("warehouse: %s: %v", what, err)
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "error": "the store did not answer"})
	}
}

// InventoryForIssue is what can be issued to one person: assets in a bin and
// counted stock their department (or General) holds.
func (a *API) InventoryForIssue(c *gin.Context) {
	ctx := c.Request.Context()
	department := ""
	if no := strings.TrimSpace(c.Query("employee_no")); no != "" {
		p, err := a.Store.PersonForIssue(ctx, no)
		if err != nil {
			answer(c, nil, err)
			return
		}
		department = p.Department
	}
	cat, err := a.Warehouse.Catalogue(ctx, department)
	if err != nil {
		a.warehouseError(c, "catalogue", err)
		return
	}
	c.JSON(http.StatusOK, cat)
}

// IssueFromInventory hands one person tagged assets and counted gear.
func (a *API) IssueFromInventory(c *gin.Context) {
	var body struct {
		EmployeeNo string                `json:"employee_no"`
		Assets     []string              `json:"assets"`
		Stock      []warehouse.StockLine `json:"stock"`
		Notes      string                `json:"notes"`
	}
	if !bind(c, &body) {
		return
	}
	me, ok := a.requireSigner(c)
	if !ok {
		return
	}
	if len(body.Assets) == 0 && len(body.Stock) == 0 {
		c.JSON(http.StatusConflict, gin.H{"ok": false, "error": "Add at least one item."})
		return
	}
	ctx := c.Request.Context()
	p, err := a.Store.PersonForIssue(ctx, body.EmployeeNo)
	if err != nil {
		answer(c, nil, err)
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" {
		key = uuid.NewString()
	}
	res, err := a.Warehouse.Issue(ctx, warehouse.IssueRequest{
		EmployeeNo: p.EmployeeNo, Name: p.Name, Department: p.Department, IssuedBy: me,
		Notes: strings.TrimSpace(body.Notes), Assets: body.Assets, Stock: body.Stock,
	}, "hr-issue-"+key)
	if err != nil {
		a.warehouseError(c, "issue to "+p.EmployeeNo, err)
		return
	}
	assets := make([]store.IssuedAsset, 0, len(res.Assets))
	for _, x := range res.Assets {
		assets = append(assets, store.IssuedAsset{Tag: x.Tag, Name: x.Name, SKU: x.SKU, Class: x.Class, Condition: x.Condition})
	}
	stock := make([]store.IssuedStock, 0, len(res.Stock))
	for _, x := range res.Stock {
		stock = append(stock, store.IssuedStock{SKU: x.SKU, Name: x.Name, UOM: x.UOM, Qty: x.Qty})
	}
	if err := a.Store.RecordInventoryIssue(ctx, p, me, res.IssueNo, assets, stock); err != nil {
		// The store has handed them over; HR failed to write it down. A retry
		// with the same key gets the store's answer again and records it.
		log.Printf("staff issue: the store issued to %s (issue %s, %d assets) but HR could not record it: %v",
			p.EmployeeNo, res.IssueNo, len(assets), err)
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "issue_no": res.IssueNo, "assets": len(assets), "stock": len(stock)})
}

func (a *API) ListStockIssues(c *gin.Context) {
	items, err := a.Store.ListStockIssues(c.Request.Context(), c.Query("employee_no"))
	answerItems(c, items, err)
}
