package order

import "testing"

func TestCalculateTotalUsesExactMinorUnits(t *testing.T) {
	// 0.1 + 0.2 != 0.3 in float64; ten items at $0.10 plus one at $0.20 must
	// total exactly $1.20.
	o := &Order{Items: []OrderItem{
		{SKU: "A", Quantity: 10, UnitPriceCents: 10},
		{SKU: "B", Quantity: 1, UnitPriceCents: 20},
		{SKU: "C", Quantity: 3, UnitPriceCents: 199999},
	}}
	o.CalculateTotal()
	if o.Items[0].TotalCents != 100 || o.Items[2].TotalCents != 599997 {
		t.Fatalf("line totals = %d, %d", o.Items[0].TotalCents, o.Items[2].TotalCents)
	}
	if o.TotalCents != 600117 {
		t.Fatalf("total = %d, want 600117", o.TotalCents)
	}
}
