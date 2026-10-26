package target

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsCardTender(t *testing.T) {
	// Tender types seen on target.com in 2026, plus the generic names other projects recorded.
	for _, tc := range []struct {
		kind, sub string
		card      bool
	}{
		{"TARGETDEBIT", "NONE", true},
		{"MASTERCARD", "APPLEPAY", true},
		{"VISA", "NONE", true},
		{"CREDIT_CARD", "VISA", true},
		{"MANUFACTURERCOUPON", "DIGITAL", false},
		{"GENERALLEDGERADJUSTMENT", "BAGDISCOUNT", false},
		{"GIFT_CARD", "", false},
		{"TARGETGIFTCARD", "NONE", false},
		{"CASH", "", false},
	} {
		assert.Equal(t, tc.card, IsCardTender(tc.kind, tc.sub), "%s/%s", tc.kind, tc.sub)
	}
}

func TestPaymentFieldsOfBothFormats(t *testing.T) {
	var receipt, online PaymentTransaction
	require.NoError(t, json.Unmarshal([]byte(`{"amount":"0.15","payment_type":"GENERALLEDGERADJUSTMENT","payment_sub_type":"BAGDISCOUNT","payment_sub_type_value":"Reusable Bag Discount"}`), &receipt))
	require.NoError(t, json.Unmarshal([]byte(`{"amount":22.72,"payment_type":"MASTERCARD","payment_subtype":"APPLEPAY","guest_display_payment_type":"Mastercard"}`), &online))

	assert.Equal(t, "BAGDISCOUNT", receipt.SubType())
	assert.Equal(t, "Reusable Bag Discount", receipt.DisplayName())
	assert.False(t, receipt.IsCard())
	assert.Equal(t, "APPLEPAY", online.SubType())
	assert.Equal(t, "Mastercard", online.DisplayName())
	assert.True(t, online.IsCard())
	assert.InDelta(t, 22.72, float64(online.Amount), 1e-9)
}

func TestInvoiceCharges(t *testing.T) {
	var list InvoiceList
	loadJSON(t, "split_invoices.json", &list)
	charges := list.Charges()
	require.Len(t, charges, 2, "the return is not a charge")
	assert.Equal(t, "2001", charges[0].ID, "oldest first")
	assert.Equal(t, "2002", charges[1].ID)
	assert.Empty(t, (&InvoiceList{}).Charges())
}

func TestItemName(t *testing.T) {
	assert.Equal(t, "Freezer Storage Bags - 40ct - up&up™", Item{Description: "Freezer Storage Bags - 40ct -  up&#38;up&#8482;"}.Name())
	assert.Equal(t, "Big Coloring Book", Item{Description: "<b>Big</b> Coloring\nBook"}.Name())
	assert.Empty(t, Item{}.Name())
}

func TestParseTime(t *testing.T) {
	for in, want := range map[string]string{
		"2026-02-01T19:31:36-06:00":     "2026-02-01T19:31:36-06:00",
		"2026-02-01T19:31:36.123Z":      "2026-02-01T19:31:36Z",
		"2026-02-01T19:31:36":           "2026-02-01T19:31:36Z",
		"2026-02-01T19:31:36.5":         "2026-02-01T19:31:36Z",
		"2026-02-01":                    "2026-02-01T00:00:00Z",
		"  2026-02-01T19:31:36+00:00  ": "2026-02-01T19:31:36Z",
	} {
		assert.Equal(t, want, ParseTime(in).Truncate(time.Second).Format(time.RFC3339), in)
	}
	assert.True(t, ParseTime("Feb 1, 2026").IsZero())
}

// Target moves the items it cancels (out of stock, or a later date the guest declined) to a package
// of their own with status STAT_CANCELED, and leaves their quantity at 1. Seen in 15 of 94 orders.
const cancelledPackages = `[
	{"grouping_metadata": {"status": "STAT_ORDER_PICKED_UP"}, "fulfillment": {"status": {"key": "STAT_ORDER_PICKED_UP", "code": "3700.003"}},
	 "order_lines": [{"order_line_key": "k1", "quantity": 1, "item": {"tcin": "11111111", "description": "Ceramic Coffee Mug", "unit_price": 25.00}}]},
	{"grouping_metadata": {"status": "STAT_CANCELED", "cancellation": {"cancel_reason_code": "GUEST_CANCEL_REPROMISE"}},
	 "fulfillment": {"status": {"key": "STAT_CANCELED", "code": "9000"}},
	 "order_lines": [{"order_line_key": "k2", "quantity": 1, "cancellation": {"cancel_reason_code": "GUEST_CANCEL_REPROMISE"},
		"item": {"tcin": "22222222", "description": "Glass Food Storage Set", "unit_price": 19.99}}]}
]`

func TestCancelledPackagesAreLeftOut(t *testing.T) {
	var packages []Package
	require.NoError(t, json.Unmarshal([]byte(cancelledPackages), &packages))
	assert.False(t, packages[0].Cancelled())
	assert.True(t, packages[1].Cancelled())

	order := OnlineOrder{Packages: packages}
	require.Len(t, order.Lines(), 1)
	assert.Equal(t, "Ceramic Coffee Mug", order.Lines()[0].Item.Name())

	entry := OrderSummary{OrderNumber: "912002900000001", Packages: packages}
	require.Len(t, entry.Lines(), 1, "history entries list the cancelled package too")
	assert.Equal(t, "11111111", entry.Lines()[0].Item.TCIN)
}
