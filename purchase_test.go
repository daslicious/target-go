package target

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeHistory struct {
	pages []*OrderHistoryResponse
	calls []int
}

func (f *fakeHistory) OrderHistory(_ context.Context, _ string, page, _ int) (*OrderHistoryResponse, error) {
	f.calls = append(f.calls, page)
	if page > len(f.pages) {
		return &OrderHistoryResponse{}, nil
	}
	return f.pages[page-1], nil
}

func historyPage(totalPages int, dates ...string) *OrderHistoryResponse {
	resp := &OrderHistoryResponse{TotalPages: totalPages}
	for i, d := range dates {
		resp.Orders = append(resp.Orders, OrderSummary{OrderNumber: fmt.Sprintf("9120%s%d", d[5:7]+d[8:10], i), OrderDate: d})
	}
	return resp
}

func TestHistorySince(t *testing.T) {
	ctx := context.Background()
	since := time.Date(2026, 9, 9, 0, 0, 0, 0, time.UTC)

	f := &fakeHistory{pages: []*OrderHistoryResponse{
		historyPage(5, "2026-10-01", "2026-09-25"),
		historyPage(5, "2026-09-12", "2026-09-01"), // reaches back past since: stop here
		historyPage(5, "2026-08-20", "2026-08-10"),
	}}
	orders, complete, err := HistorySince(ctx, f, PurchaseOnline, since, 2, 10)
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Equal(t, []int{1, 2}, f.calls)
	assert.Len(t, orders, 4, "the last page is returned whole")

	f = &fakeHistory{pages: []*OrderHistoryResponse{historyPage(5, "2026-10-01", "2026-09-30"), historyPage(5, "2026-09-29", "2026-09-28")}}
	_, complete, err = HistorySince(ctx, f, PurchaseOnline, since, 2, 2)
	require.NoError(t, err)
	assert.False(t, complete, "stopped at maxPages with more left")

	f = &fakeHistory{pages: []*OrderHistoryResponse{historyPage(1, "2026-10-01", "2026-09-30")}}
	_, complete, err = HistorySince(ctx, f, PurchaseOnline, since, 2, 2)
	require.NoError(t, err)
	assert.True(t, complete, "total_pages says that was all")
	assert.Equal(t, []int{1}, f.calls)
}

func TestPurchaseFromStore(t *testing.T) {
	var receipt StoreOrder
	loadJSON(t, "store_order.json", &receipt)
	p := PurchaseFromStore(&receipt)

	assert.Equal(t, "6032-2290-0172-8918", p.ID)
	assert.Equal(t, KindStore, p.Kind)
	assert.Equal(t, "2026-09-26T18:31:36-07:00", p.PlacedAt)
	assert.Equal(t, "1234", p.StoreID)
	assert.InDelta(t, 24.42, p.Total, 1e-9)
	assert.InDelta(t, 24.42, p.CardCharged, 1e-9)
	require.Len(t, p.Items, 4, "the $0 paper bag stays; it is on the receipt")
	assert.Equal(t, PurchaseItem{TCIN: "13202943", Name: "Whole Wheat Penne Pasta - 16oz", Quantity: 2, UnitPrice: 3.49, Price: 6.98, ProductType: "GROCERY"}, p.Items[0])
	assert.Equal(t, "Men's Crew Socks 6pk - Gray", p.Items[1].Name)
	assert.Equal(t, []Payment{{Type: "CREDIT_CARD", Amount: 24.42, Card: true}}, p.Payments)

	receipt.PaymentTransactions = []PaymentTransaction{
		{PaymentType: "GENERALLEDGERADJUSTMENT", PaymentSubType: "BAGDISCOUNT", SubTypeValue: "Reusable Bag Discount", Amount: 0.15},
		{PaymentType: "TARGETDEBIT", PaymentSubType: "NONE", SubTypeValue: "Target Circle Debit Card", Amount: 24.27},
	}
	assert.InDelta(t, 24.27, PurchaseFromStore(&receipt).CardCharged, 1e-9, "the bag discount isn't charged")
}

func TestPurchaseFromOnlineWithCharges(t *testing.T) {
	var order OnlineOrder
	var first, second Invoice
	loadJSON(t, "split_order.json", &order)
	loadJSON(t, "split_invoice_2001.json", &first)
	loadJSON(t, "split_invoice_2002.json", &second)
	p := PurchaseFromOnline(&order, []*Invoice{&first, &second})

	assert.Equal(t, "912002800000001", p.ID)
	assert.Equal(t, KindOnline, p.Kind)
	assert.InDelta(t, 72.69, p.Total, 1e-9)
	require.Len(t, p.Charges, 2)
	c := p.Charges[0]
	assert.Equal(t, "2001", c.InvoiceID)
	assert.InDelta(t, 25.82, c.Total, 1e-9)
	assert.InDelta(t, 25.82, c.CardCharged, 1e-9)
	require.Len(t, c.Lines, 3)
	assert.Equal(t, ChargeLine{TCIN: "89120321", Name: "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464", Quantity: 1, Amount: 21.54}, c.Lines[0])
	assert.True(t, c.Lines[2].Fee, "the PAPER_BAG line isn't on the order")
	assert.False(t, c.Lines[1].Fee)
	sum := 0.0
	for _, l := range append(p.Charges[0].Lines, p.Charges[1].Lines...) {
		sum += l.Amount
	}
	assert.InDelta(t, 25.82+46.87, sum, 0.005)

	// A coupon pays part of an invoice: it's in the total but not charged.
	first.Payments = []InvoicePayment{{Type: "MANUFACTURERCOUPON", SubType: "DIGITAL", TotalCharged: 1}, {Type: "VISA", SubType: "NONE", TotalCharged: 24.82}}
	assert.InDelta(t, 24.82, PurchaseFromOnline(&order, []*Invoice{&first}).Charges[0].CardCharged, 1e-9)

	// The order's payments can leave a tender out (seen: a second gift card only the invoice listed);
	// with its invoices read, the card charge is what they charged.
	first.Payments = []InvoicePayment{{Type: "TARGETGIFTCARD", SubType: "NONE", TotalCharged: 20}, {Type: "TARGETDEBIT", SubType: "NONE", TotalCharged: 5.82}}
	order.Payments = []PaymentTransaction{{PaymentType: "TARGETDEBIT", Amount: 52.69}}
	assert.InDelta(t, 5.82+46.87, PurchaseFromOnline(&order, []*Invoice{&first, &second}).CardCharged, 1e-9)
}

// Target lists an online order's payments net of later refunds: a bag fee refunded days after the
// charge left the card payment below what the bank had been charged. What the card was charged is
// the total less what gift cards paid (71 of 72 orders matched the bank this way).
func TestPurchaseFromOnlineCardCharged(t *testing.T) {
	var order OnlineOrder
	loadJSON(t, "online_order.json", &order)
	charged := func(payments ...PaymentTransaction) float64 {
		order.Payments = payments
		return PurchaseFromOnline(&order, nil).CardCharged
	}
	assert.InDelta(t, 35.67, charged(PaymentTransaction{PaymentType: "TARGETDEBIT", Amount: 35.17}), 1e-9, "a later refund doesn't lower the charge")
	assert.InDelta(t, 25.67, charged(PaymentTransaction{PaymentType: "TARGETDEBIT", Amount: 25.67}, PaymentTransaction{PaymentType: "TARGETGIFTCARD", Amount: 10}), 1e-9)
	assert.InDelta(t, 0, charged(PaymentTransaction{PaymentType: "TARGETGIFTCARD", Amount: 35.67}), 1e-9, "paid with a gift card: nothing charged")
	assert.InDelta(t, 35.67, charged(), 1e-9, "no payments listed: the total")

	var packages []Package
	require.NoError(t, json.Unmarshal([]byte(cancelledPackages), &packages))
	order.Packages = packages
	p := PurchaseFromOnline(&order, nil)
	require.Len(t, p.Items, 1, "cancelled items aren't items")
	assert.Equal(t, "Ceramic Coffee Mug", p.Items[0].Name)
}

func TestClientPurchase(t *testing.T) {
	var paths []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/post_orders/v1/912002800000001":
			serveFile(t, "split_order.json")(w, r)
		case "/post_order_invoices/v1/orders/912002800000001/invoices":
			serveFile(t, "split_invoices.json")(w, r)
		case "/post_order_invoices/v1/orders/912002800000001/invoices/2001":
			serveFile(t, "split_invoice_2001.json")(w, r)
		case "/post_order_invoices/v1/orders/912002800000001/invoices/2002":
			serveFile(t, "split_invoice_2002.json")(w, r)
		case "/guest_order_aggregations/v1/6032-2290-0172-8918/store_order_details":
			serveFile(t, "store_order.json")(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()

	online, err := client.Purchase(ctx, "912002800000001")
	require.NoError(t, err)
	assert.Len(t, online.Charges, 2, "the return invoice isn't read")
	assert.Equal(t, []string{
		"/post_orders/v1/912002800000001",
		"/post_order_invoices/v1/orders/912002800000001/invoices",
		"/post_order_invoices/v1/orders/912002800000001/invoices/2001",
		"/post_order_invoices/v1/orders/912002800000001/invoices/2002",
	}, paths)

	paths = nil
	receipt, err := client.Purchase(ctx, "6032-2290-0172-8918")
	require.NoError(t, err)
	assert.Equal(t, KindStore, receipt.Kind)
	assert.Len(t, paths, 1)

	_, err = client.Purchase(ctx, "912002800000404")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestClientSummaries(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("order_purchase_type") == PurchaseStore {
			serveFile(t, "history_store.json")(w, r)
			return
		}
		serveFile(t, "history_online.json")(w, r)
	})
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	summaries, complete, err := client.Summaries(context.Background(), ListOptions{Since: since})
	require.NoError(t, err)
	assert.True(t, complete)
	var ids []string
	for _, s := range summaries {
		ids = append(ids, s.ID+" "+s.Kind+" "+s.PlacedAt[:10])
		assert.False(t, ParseTime(s.PlacedAt).Before(since))
	}
	assert.Equal(t, []string{
		"6032-2290-0172-8918 store 2026-09-26",
		"6032-2290-0172-0001 store 2026-09-20", // 16:00 UTC
		"912002749053897 online 2026-09-20",    // 10:02 UTC
	}, ids, "newest first; the July receipt is before since")
	assert.Equal(t, "Return", summaries[1].OrderType)

	onlyOnline, _, err := client.Summaries(context.Background(), ListOptions{Since: since, Until: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Kinds: []string{KindOnline}})
	require.NoError(t, err)
	require.Len(t, onlyOnline, 1)
	assert.Equal(t, "912002749053897", onlyOnline[0].ID)
	assert.Equal(t, "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464", onlyOnline[0].Items[0].Name)

	_, _, err = client.Summaries(context.Background(), ListOptions{Since: since, Kinds: []string{"mail"}})
	assert.Error(t, err)
}
