// Package target reads a person's own order history from target.com: online orders, in-store
// receipts linked to their Target Circle account, and the invoices (charges) of online orders. It
// calls the JSON APIs target.com's own order pages use, with a signed-in browser session copied out
// of DevTools, and renews that session without a browser. PROTOCOL.md describes the APIs.
package target

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Response types for Target's order APIs on api.target.com. Target publishes no documentation for
// these; the field names are what target.com's own order pages received in 2026. Only the fields
// worth reading are declared, and every amount goes through Money because Target sends dollar
// amounts as strings ("12.34") in some responses and as numbers in others.

// OrderHistoryResponse is one page of order summaries: post_orders/v1/orders/history (online) or
// guest_order_aggregations/v1/order_history (in store).
type OrderHistoryResponse struct {
	TotalOrders int            `json:"total_orders"`
	TotalPages  int            `json:"total_pages"`
	Orders      []OrderSummary `json:"orders"`
}

// OrderSummary is one order in a history list. The two lists differ: in-store entries have
// store_receipt_id, placed_date and order_lines; online entries have order_number, order_date and
// packages. Neither has item prices.
type OrderSummary struct {
	OrderNumber       string      `json:"order_number"`
	StoreReceiptID    string      `json:"store_receipt_id"`
	StoreID           string      `json:"store_id"`
	PlacedDate        string      `json:"placed_date"`
	OrderDate         string      `json:"order_date"`
	OrderPurchaseType string      `json:"order_purchase_type"`
	OrderType         string      `json:"order_type"`
	Summary           Totals      `json:"summary"`
	OrderLines        []OrderLine `json:"order_lines"`
	Packages          []Package   `json:"packages"`
}

// Date returns when the order was placed, as Target sent it.
func (s OrderSummary) Date() string {
	return firstNonEmpty(s.PlacedDate, s.OrderDate)
}

// Lines returns the order's item lines from either list format, without cancelled packages.
func (s OrderSummary) Lines() []OrderLine {
	if len(s.OrderLines) > 0 {
		return s.OrderLines
	}
	return packageLines(s.Packages)
}

// ID returns the order number, or the receipt id for an in-store purchase.
func (s OrderSummary) ID() string {
	if s.OrderNumber != "" {
		return s.OrderNumber
	}
	return s.StoreReceiptID
}

// Totals is the pricing block of an order.
type Totals struct {
	GrandTotal        Money `json:"grand_total"`
	TotalProductPrice Money `json:"total_product_price"`
	TotalTaxes        Money `json:"total_taxes"`
}

// OnlineOrder is post_orders/v1/{order_number}. Items are grouped by package (shipment).
type OnlineOrder struct {
	OrderNumber string               `json:"order_number"`
	OrderDate   string               `json:"order_date"`
	OrderType   string               `json:"order_type"`
	Summary     Totals               `json:"summary"`
	Packages    []Package            `json:"packages"`
	Payments    []PaymentTransaction `json:"payments"`
}

// Lines returns the order's item lines from every package Target didn't cancel.
func (o *OnlineOrder) Lines() []OrderLine {
	return packageLines(o.Packages)
}

func packageLines(packages []Package) []OrderLine {
	var lines []OrderLine
	for _, pkg := range packages {
		if !pkg.Cancelled() {
			lines = append(lines, pkg.OrderLines...)
		}
	}
	return lines
}

// Package is one shipment, pickup or delivery of an online order.
type Package struct {
	GroupingMetadata struct {
		Status string `json:"status"` // e.g. STAT_ORDER_PICKED_UP, STAT_DELIVERED, STAT_CANCELED
	} `json:"grouping_metadata"`
	Fulfillment struct {
		Status struct {
			Key string `json:"key"` // as GroupingMetadata.Status
		} `json:"status"`
	} `json:"fulfillment"`
	OrderLines []OrderLine `json:"order_lines"`
}

// Cancelled reports whether Target cancelled the package: the items it couldn't supply (out of
// stock, or a later date the guest declined) are moved to a package of their own with status
// STAT_CANCELED. Their quantity stays as ordered, but they weren't charged.
func (p Package) Cancelled() bool {
	return p.GroupingMetadata.Status == "STAT_CANCELED" || p.Fulfillment.Status.Key == "STAT_CANCELED"
}

// StoreOrder is guest_order_aggregations/v1/{receipt_id}/store_order_details, one in-store receipt.
type StoreOrder struct {
	StoreReceiptID      string               `json:"store_receipt_id"`
	StoreID             string               `json:"store_id"`
	OrderPurchaseDate   string               `json:"order_purchase_date"`
	OrderType           string               `json:"order_type"`
	GrandTotal          Money                `json:"grand_total"`
	Summary             Totals               `json:"summary"`
	OrderLines          []OrderLine          `json:"order_lines"`
	PaymentTransactions []PaymentTransaction `json:"payment_transactions"`
}

// OrderLine is one item line. In-store history entries have only original_quantity; the other
// responses have quantity as well.
type OrderLine struct {
	OrderLineKey     string   `json:"order_line_key"`
	LineNumber       int      `json:"line_number"`
	Quantity         *float64 `json:"quantity"`
	OriginalQuantity float64  `json:"original_quantity"`
	Item             Item     `json:"item"`
}

// Qty returns the line's quantity: quantity when present, else original_quantity, else 1. Lines in
// a cancelled package keep their quantity (see Package.Cancelled).
func (l OrderLine) Qty() float64 {
	switch {
	case l.Quantity != nil:
		return *l.Quantity
	case l.OriginalQuantity > 0:
		return l.OriginalQuantity
	default:
		return 1
	}
}

// Item is the product on an order line. Description can contain HTML entities (&#38;, &#8482;),
// and Target sometimes leaves the catalog fields (description, product type) out of a line.
type Item struct {
	TCIN                  string                `json:"tcin"`
	Description           string                `json:"description"`
	UnitPrice             Money                 `json:"unit_price"`
	ListPrice             Money                 `json:"list_price"`
	ProductClassification ProductClassification `json:"product_classification"`
}

// Name returns the description as plain text: HTML entities decoded, markup and extra spaces removed.
func (i Item) Name() string {
	return CleanText(i.Description)
}

var tags = regexp.MustCompile(`<[^>]*>`)

// CleanText decodes HTML entities and strips markup from text Target sends (item descriptions).
func CleanText(s string) string {
	s = html.UnescapeString(tags.ReplaceAllString(s, ""))
	return strings.Join(strings.Fields(s), " ")
}

// ProductClassification is Target's own category for an item (e.g. GROCERY, APPAREL, HOME).
type ProductClassification struct {
	ProductTypeName    string `json:"product_type_name"`
	ProductSubtypeName string `json:"product_subtype_name"`
}

// PaymentTransaction is one tender: payment_transactions on a receipt, payments on an online order.
// Besides cards, Target lists gift cards, manufacturer coupons and adjustments such as the
// reusable-bag discount as tenders; IsCard tells them apart.
type PaymentTransaction struct {
	PaymentType string `json:"payment_type"`
	// The subtype is payment_sub_type on receipts and payment_subtype on online orders.
	PaymentSubType string `json:"payment_sub_type"`
	PaymentSubtype string `json:"payment_subtype"`
	// The name target.com shows: payment_sub_type_value on receipts, guest_display_payment_type
	// on online orders.
	SubTypeValue string `json:"payment_sub_type_value"`
	DisplayType  string `json:"guest_display_payment_type"`
	Amount       Money  `json:"amount"`
}

// SubType returns the tender's subtype from either response format.
func (p PaymentTransaction) SubType() string {
	return firstNonEmpty(p.PaymentSubType, p.PaymentSubtype)
}

// DisplayName returns the tender's name as target.com shows it ("Target Circle Debit Card").
func (p PaymentTransaction) DisplayName() string { return firstNonEmpty(p.SubTypeValue, p.DisplayType) }

// IsCard reports whether the tender was charged to a card or account (see IsCardTender).
func (p PaymentTransaction) IsCard() bool { return IsCardTender(p.PaymentType, p.SubType()) }

// IsCardTender reports whether a tender of this type and subtype is money charged to a card or
// bank account, which is what shows up on a statement. Not charged: gift cards, cash,
// manufacturer coupons (MANUFACTURERCOUPON) and adjustments such as the reusable-bag discount
// (GENERALLEDGERADJUSTMENT / BAGDISCOUNT).
func IsCardTender(paymentType, subType string) bool {
	kind := strings.ToUpper(paymentType + " " + subType)
	for _, notCharged := range []string{"GIFT", "CASH", "COUPON", "ADJUSTMENT", "DISCOUNT"} {
		if strings.Contains(kind, notCharged) {
			return false
		}
	}
	return true
}

// InvoiceList is post_order_invoices/v1/orders/{order_number}/invoices: one invoice per charge of
// an online order, plus refunds. An order shipped in several packages can be charged once per
// shipment, and each charge is a separate card transaction.
type InvoiceList struct {
	Invoices []InvoiceSummary `json:"invoices"`
}

// InvoiceSummary is one entry of an InvoiceList. Type is SHIPMENT for a charge (store pickups
// included); Amount is the invoice total.
type InvoiceSummary struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Date   string `json:"date"`
	Amount Money  `json:"amount"`
}

// Charges returns the invoices that charged the order (not its returns or refunds), oldest first.
func (l *InvoiceList) Charges() []InvoiceSummary {
	var charges []InvoiceSummary
	for _, inv := range l.Invoices {
		kind := strings.ToUpper(inv.Type)
		if inv.Amount > 0 && !strings.Contains(kind, "RETURN") && !strings.Contains(kind, "REFUND") {
			charges = append(charges, inv)
		}
	}
	slices.SortStableFunc(charges, func(a, b InvoiceSummary) int {
		if c := ParseTime(a.Date).Compare(ParseTime(b.Date)); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return charges
}

// Invoice is post_order_invoices/v1/orders/{order_number}/invoices/{id}: the lines one charge paid
// for. TotalAmount includes what coupons and gift cards paid.
type Invoice struct {
	ID          string           `json:"id"`
	Type        string           `json:"type"`
	Date        string           `json:"date"`
	TotalAmount Money            `json:"total_amount"`
	Payments    []InvoicePayment `json:"payments"`
	Lines       []InvoiceLine    `json:"lines"`
}

// InvoicePayment is one tender of an invoice.
type InvoicePayment struct {
	Type         string `json:"type"`
	SubType      string `json:"sub_type"`
	SubTypeValue string `json:"sub_type_value"`
	TotalCharged Money  `json:"total_charged"`
}

// IsCard reports whether the tender was charged to a card or account (see IsCardTender).
func (p InvoicePayment) IsCard() bool { return IsCardTender(p.Type, p.SubType) }

// InvoiceLine is one line of an invoice. EffectiveAmount is what the line cost: after its
// discounts, with its shipping and its own tax. An invoice's effective amounts add up to its total.
// Item has only tcin and description; Target's product type is on the order line with the same
// key. A line whose key isn't on the order is a fee (the bag fee comes as a PAPER_BAG line).
type InvoiceLine struct {
	OrderLineKey    string  `json:"order_line_key"`
	Quantity        float64 `json:"quantity"`
	UnitPrice       Money   `json:"unit_price"`
	TotalTax        Money   `json:"total_tax"`
	EffectiveAmount Money   `json:"effective_amount"`
	Item            Item    `json:"item"`
}

// Money is a dollar amount that Target may send as a string ("12.34"), a number, or null.
type Money float64

// UnmarshalJSON accepts "12.34", "$12.34", "1,234.56", 12.34, "" and null.
func (m *Money) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || string(data) == "null" {
		*m = 0
		return nil
	}
	s := string(data)
	if data[0] == '"' {
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.NewReplacer("$", "", ",", "").Replace(strings.TrimSpace(s))
		if s == "" {
			*m = 0
			return nil
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("target: bad amount %s: %w", data, err)
	}
	*m = Money(v)
	return nil
}

// ParseTime reads Target's timestamps ("2026-02-01T19:31:36-06:00", "2026-02-01T19:31:36.000Z",
// "2026-02-01T19:31:36", "2026-02-01"). It returns the zero time if none fits. In-store receipts
// carry a Central time offset whatever the store's own time zone.
func ParseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
