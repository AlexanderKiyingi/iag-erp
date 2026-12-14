package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Deleting a production order cancels it and keeps the row, because
// iag-production holds orders by po_num; a running or completed order is
// refused.
func TestDeleteProductionOrderCancels(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = f.store.pool.Exec(ctx, `DELETE FROM erp_production_orders WHERE po_num LIKE $1`, f.prefix+"%")
	})
	mk := func(suffix, status string) string {
		t.Helper()
		po, err := f.store.CreateProductionOrder(ctx, CreateProductionOrderInput{
			PONum: f.prefix + "-" + suffix, Customer: "C", Product: "P", QtyKg: 10, Status: status,
		})
		if err != nil {
			t.Fatal(err)
		}
		return po.PONum
	}

	queued := mk("Q", "queued")
	if err := f.store.DeleteProductionOrder(ctx, queued); err != nil {
		t.Fatalf("queued: %v", err)
	}
	po, err := f.store.getProductionOrderByNum(ctx, queued)
	if err != nil || po.Status != "cancelled" {
		t.Fatalf("queued order after delete: %+v, %v; want kept and cancelled", po, err)
	}
	if err := f.store.DeleteProductionOrder(ctx, queued); err != nil {
		t.Fatalf("cancelling again should be a no-op: %v", err)
	}

	for _, status := range []string{"running", "completed"} {
		n := mk(strings.ToUpper(status[:1]), status)
		err := f.store.DeleteProductionOrder(ctx, n)
		if !errors.Is(err, ErrConflict) || !strings.Contains(strings.ToLower(err.Error()), "let it finish") {
			t.Fatalf("%s: err = %v, want a conflict", status, err)
		}
		if po, _ := f.store.getProductionOrderByNum(ctx, n); po == nil || po.Status != status {
			t.Fatalf("%s order changed: %+v", status, po)
		}
	}

	if err := f.store.DeleteProductionOrder(ctx, f.prefix+"-NONE"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}
