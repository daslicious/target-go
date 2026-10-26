package target

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// The types in this file give online orders and in-store receipts one shape, with amounts as plain
// numbers and names as plain text, for programs that don't want to learn Target's two formats.

// Kinds of purchase.
const (
	KindOnline = "online"
	KindStore  = "store"
)

// Summary is an order history entry. History entries carry no prices, and an in-store entry may
// list fewer items than its receipt.
type Summary struct {
	ID        string        `json:"id" jsonschema:"order number (online) or receipt id (in store)"`
	Kind      string        `json:"kind" jsonschema:"online or store"`
	PlacedAt  string        `json:"placed_at" jsonschema:"when it was placed, RFC 3339 as Target sent it"`
	Date      string        `json:"date" jsonschema:"the day it was placed, YYYY-MM-DD in the local time zone"`
	Total     float64       `json:"total" jsonschema:"grand total in dollars"`
	OrderType string        `json:"order_type,omitempty" jsonschema:"Target's order type, e.g. Sales or STORES"`
	Items     []SummaryItem `json:"items"`
}

// SummaryItem is an item of a Summary.
type SummaryItem struct {
	TCIN     string  `json:"tcin,omitempty" jsonschema:"Target's item number"`
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity"`
}

// Purchase is an online order or in-store receipt with its items, payments and, for an online
// order, its charges.
type Purchase struct {
	ID          string         `json:"id" jsonschema:"order number (online) or receipt id (in store)"`
	Kind        string         `json:"kind" jsonschema:"online or store"`
	PlacedAt    string         `json:"placed_at" jsonschema:"when it was placed, RFC 3339 as Target sent it"`
	Date        string         `json:"date" jsonschema:"the day it was placed, YYYY-MM-DD in the local time zone"`
	StoreID     string         `json:"store_id,omitempty" jsonschema:"Target store number (in store)"`
	Total       float64        `json:"total" jsonschema:"grand total in dollars"`
	Subtotal    float64        `json:"subtotal" jsonschema:"item prices before order discounts and tax"`
	Tax         float64        `json:"tax"`
	CardCharged float64        `json:"card_charged" jsonschema:"what was charged to cards or accounts: the total less gift cards, coupons and after-total discounts"`
	Items       []PurchaseItem `json:"items"`
	Payments    []Payment      `json:"payments"`
	Charges     []Charge       `json:"charges,omitempty" jsonschema:"online orders: one per card charge (invoice), oldest first; an order shipped in parts can be charged once per shipment"`
}

// PurchaseItem is an item line of a Purchase. Cancelled lines are left out.
type PurchaseItem struct {
	TCIN           string  `json:"tcin,omitempty" jsonschema:"Target's item number"`
	Name           string  `json:"name"`
	Quantity       float64 `json:"quantity"`
	UnitPrice      float64 `json:"unit_price"`
	Price          float64 `json:"price" jsonschema:"unit price times quantity, before order discounts and tax"`
	ProductType    string  `json:"product_type,omitempty" jsonschema:"Target's category, e.g. GROCERY"`
	ProductSubtype string  `json:"product_subtype,omitempty"`
}

// Payment is a tender of a Purchase or Charge.
type Payment struct {
	Type    string  `json:"type" jsonschema:"Target's tender type, e.g. TARGETDEBIT, VISA, MANUFACTURERCOUPON"`
	SubType string  `json:"sub_type,omitempty"`
	Name    string  `json:"name,omitempty" jsonschema:"the tender's name as target.com shows it"`
	Amount  float64 `json:"amount"`
	Card    bool    `json:"card" jsonschema:"charged to a card or account (not a gift card, coupon or discount)"`
}

// Charge is one invoice of an online order: one card charge.
type Charge struct {
	InvoiceID   string       `json:"invoice_id"`
	ChargedAt   string       `json:"charged_at" jsonschema:"RFC 3339 as Target sent it"`
	Date        string       `json:"date" jsonschema:"YYYY-MM-DD in the local time zone"`
	Total       float64      `json:"total" jsonschema:"invoice total, including what coupons and gift cards paid"`
	CardCharged float64      `json:"card_charged"`
	Payments    []Payment    `json:"payments"`
	Lines       []ChargeLine `json:"lines"`
}

// ChargeLine is a line of a Charge.
type ChargeLine struct {
	TCIN     string  `json:"tcin,omitempty"`
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity"`
	Amount   float64 `json:"amount" jsonschema:"what the line cost: after its discounts, with its shipping and tax; a charge's amounts add up to its total"`
	Fee      bool    `json:"fee,omitempty" jsonschema:"not an item of the order, e.g. the bag fee (PAPER_BAG)"`
}

// IsReceiptID reports whether id is an in-store receipt id (digit groups joined by dashes) rather
// than an online order number (digits).
func IsReceiptID(id string) bool { return strings.Contains(id, "-") }

// SummaryOf converts a history entry.
func SummaryOf(s OrderSummary) Summary {
	kind := KindOnline
	if s.OrderNumber == "" && s.StoreReceiptID != "" {
		kind = KindStore
	}
	placed, day := times(s.Date())
	out := Summary{ID: s.ID(), Kind: kind, PlacedAt: placed, Date: day, Total: roundCents(float64(s.Summary.GrandTotal)), OrderType: s.OrderType, Items: []SummaryItem{}}
	for _, line := range s.Lines() {
		out.Items = append(out.Items, SummaryItem{TCIN: line.Item.TCIN, Name: line.Item.Name(), Quantity: line.Qty()})
	}
	return out
}

// PurchaseFromStore converts an in-store receipt.
func PurchaseFromStore(s *StoreOrder) *Purchase {
	placed, day := times(s.OrderPurchaseDate)
	p := &Purchase{
		ID: s.StoreReceiptID, Kind: KindStore, PlacedAt: placed, Date: day, StoreID: s.StoreID,
		Total:    roundCents(firstNonZero(float64(s.GrandTotal), float64(s.Summary.GrandTotal))),
		Subtotal: roundCents(float64(s.Summary.TotalProductPrice)),
		Tax:      roundCents(float64(s.Summary.TotalTaxes)),
		Items:    purchaseItems(s.OrderLines),
		Payments: payments(s.PaymentTransactions),
	}
	p.CardCharged = cardCharged(p.Payments, p.Total)
	return p
}

// PurchaseFromOnline converts an online order and the invoices of its charges (none if it hasn't
// been charged yet, or they weren't read). CardCharged adds up what the invoices charged to cards;
// without invoices it's the total less what gift cards paid.
func PurchaseFromOnline(o *OnlineOrder, invoices []*Invoice) *Purchase {
	placed, day := times(o.OrderDate)
	p := &Purchase{
		ID: o.OrderNumber, Kind: KindOnline, PlacedAt: placed, Date: day,
		Total:    roundCents(float64(o.Summary.GrandTotal)),
		Subtotal: roundCents(float64(o.Summary.TotalProductPrice)),
		Tax:      roundCents(float64(o.Summary.TotalTaxes)),
		Items:    purchaseItems(o.Lines()),
		Payments: payments(o.Payments),
	}
	p.CardCharged = totalLessNonCard(p.Payments, p.Total)

	names, keys := map[string]string{}, map[string]bool{}
	for _, line := range o.Lines() {
		if name := line.Item.Name(); name != "" && line.Item.TCIN != "" {
			names[line.Item.TCIN] = name
		}
		if line.OrderLineKey != "" {
			keys[line.OrderLineKey] = true
		}
	}
	for _, inv := range invoices {
		chargedAt, chargeDay := times(inv.Date)
		charge := Charge{InvoiceID: inv.ID, ChargedAt: chargedAt, Date: chargeDay, Total: roundCents(float64(inv.TotalAmount)), Payments: []Payment{}, Lines: []ChargeLine{}}
		for _, t := range inv.Payments {
			charge.Payments = append(charge.Payments, Payment{Type: t.Type, SubType: t.SubType, Name: t.SubTypeValue, Amount: roundCents(float64(t.TotalCharged)), Card: t.IsCard()})
		}
		charge.CardCharged = cardCharged(charge.Payments, charge.Total)
		for _, l := range inv.Lines {
			name := l.Item.Name()
			if name == "" {
				name = names[l.Item.TCIN]
			}
			charge.Lines = append(charge.Lines, ChargeLine{
				TCIN: l.Item.TCIN, Name: name, Quantity: l.Quantity, Amount: roundCents(float64(l.EffectiveAmount)),
				Fee: len(keys) > 0 && !keys[l.OrderLineKey],
			})
		}
		p.Charges = append(p.Charges, charge)
	}
	if len(p.Charges) > 0 {
		// What the invoices charged is what the bank saw; the order's payments can leave a tender out.
		card := 0.0
		for _, charge := range p.Charges {
			card += charge.CardCharged
		}
		p.CardCharged = roundCents(card)
	}
	return p
}

// Purchase fetches one order or receipt by id. For an online order it also reads the invoice of
// every charge: two requests plus one per charge, where a receipt takes one.
func (c *Client) Purchase(ctx context.Context, id string) (*Purchase, error) {
	if IsReceiptID(id) {
		receipt, err := c.StoreOrder(ctx, id)
		if err != nil {
			return nil, err
		}
		return PurchaseFromStore(receipt), nil
	}
	order, err := c.OnlineOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	number := firstNonEmpty(order.OrderNumber, id)
	order.OrderNumber = number
	list, err := c.Invoices(ctx, number)
	if err != nil {
		return nil, fmt.Errorf("reading the invoices of order %s: %w", number, err)
	}
	var invoices []*Invoice
	for _, charge := range list.Charges() {
		invoice, err := c.Invoice(ctx, number, charge.ID)
		if err != nil {
			return nil, fmt.Errorf("reading invoice %s of order %s: %w", charge.ID, number, err)
		}
		invoices = append(invoices, invoice)
	}
	return PurchaseFromOnline(order, invoices), nil
}

// ListOptions selects orders for Summaries.
type ListOptions struct {
	Since time.Time // placed at or after (required)
	Until time.Time // placed before; zero for no end
	// Kinds is KindOnline, KindStore or both (the default).
	Kinds []string
	// MaxPages caps the history pages read per kind (10 orders a page); default 10.
	MaxPages int
}

// Summaries lists the orders placed in the chosen period, newest first. It reads one history
// page per 10 orders of each kind. complete is false if it stopped at MaxPages.
func (c *Client) Summaries(ctx context.Context, opts ListOptions) ([]Summary, bool, error) {
	kinds := opts.Kinds
	if len(kinds) == 0 {
		kinds = []string{KindOnline, KindStore}
	}
	maxPages := cmp.Or(opts.MaxPages, 10)
	var out []Summary
	complete := true
	for _, kind := range kinds {
		purchaseType := map[string]string{KindOnline: PurchaseOnline, KindStore: PurchaseStore}[kind]
		if purchaseType == "" {
			return nil, false, fmt.Errorf("target: unknown kind %q (online or store)", kind)
		}
		entries, done, err := HistorySince(ctx, c, purchaseType, opts.Since, 10, maxPages)
		if err != nil {
			return nil, false, fmt.Errorf("listing %s orders: %w", kind, err)
		}
		complete = complete && done
		for _, e := range entries {
			placed := ParseTime(e.Date())
			if e.ID() == "" || placed.Before(opts.Since) || (!opts.Until.IsZero() && !placed.Before(opts.Until)) {
				continue
			}
			out = append(out, SummaryOf(e))
		}
	}
	slices.SortStableFunc(out, func(a, b Summary) int {
		return ParseTime(b.PlacedAt).Compare(ParseTime(a.PlacedAt))
	})
	return out, complete, nil
}

func purchaseItems(lines []OrderLine) []PurchaseItem {
	items := []PurchaseItem{}
	for _, line := range lines {
		qty := line.Qty()
		if qty == 0 {
			continue
		}
		unit := float64(line.Item.UnitPrice)
		items = append(items, PurchaseItem{
			TCIN: line.Item.TCIN, Name: line.Item.Name(), Quantity: qty,
			UnitPrice: roundCents(unit), Price: roundCents(unit * qty),
			ProductType:    line.Item.ProductClassification.ProductTypeName,
			ProductSubtype: line.Item.ProductClassification.ProductSubtypeName,
		})
	}
	return items
}

func payments(tenders []PaymentTransaction) []Payment {
	out := []Payment{}
	for _, t := range tenders {
		out = append(out, Payment{Type: t.PaymentType, SubType: t.SubType(), Name: t.DisplayName(), Amount: roundCents(float64(t.Amount)), Card: t.IsCard()})
	}
	return out
}

// cardCharged adds up the card tenders; with no tenders listed it's the total.
func cardCharged(tenders []Payment, total float64) float64 {
	if len(tenders) == 0 {
		return total
	}
	sum := 0.0
	for _, t := range tenders {
		if t.Card {
			sum += t.Amount
		}
	}
	return roundCents(sum)
}

// totalLessNonCard is what an online order charged to cards: the total less what gift cards and other
// non-card tenders paid. The card amounts aren't added up because Target lists them net of later
// refunds: a bag fee refunded days after the charge leaves them below what the bank was charged.
func totalLessNonCard(tenders []Payment, total float64) float64 {
	other := 0.0
	for _, t := range tenders {
		if !t.Card {
			other += t.Amount
		}
	}
	return max(0, roundCents(total-other))
}

// times returns a Target timestamp as RFC 3339 and as the local calendar day, or "" if unreadable.
func times(s string) (string, string) {
	t := ParseTime(s)
	if t.IsZero() {
		return s, ""
	}
	return t.Format(time.RFC3339), t.In(time.Local).Format("2006-01-02")
}

func firstNonZero(values ...float64) float64 {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

func roundCents(v float64) float64 {
	return math.Round(v*100) / 100
}
