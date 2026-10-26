# Target order APIs: field notes

How target.com's own order pages fetch a signed-in person's order history, as observed from
2026-10-09 to 2026-10-11. Target publishes none of this; it is what the browser sends and receives,
and it can change without notice. This document is meant to be enough to write a client in any
language. `target-go` is one implementation; file and function names below point into it.

Order numbers, receipt ids, stores, dates, items and amounts below are made up.

## Contents

1. [Hosts and request headers](#hosts-and-request-headers)
2. [The login: cookies and tokens](#the-login-cookies-and-tokens)
3. [Getting a login out of a browser](#getting-a-login-out-of-a-browser)
4. [Renewing the login without a browser](#renewing-the-login-without-a-browser)
5. [Pacing and bot protection](#pacing-and-bot-protection)
6. [Endpoints](#endpoints)
7. [Matching orders to card charges](#matching-orders-to-card-charges)
8. [Data quirks](#data-quirks)
9. [Other projects](#other-projects)

## Hosts and request headers

| Host | Used for |
|---|---|
| `api.target.com` | every JSON API below |
| `www.target.com` | renewing the login (a page load) |

Every API request is a `GET` with:

| Header | Value |
|---|---|
| `Cookie` | the browser's whole cookie header for target.com (see below) |
| `x-api-key` | `ff457966e64d5e877fdbad070f276d18ecec4a01`, the public key target.com's web pages send (2026). A copied request carries the key the page used; prefer that. |
| `Origin` | `https://www.target.com` |
| `Referer` | `https://www.target.com/orders` |
| `Accept` | `application/json` |
| `User-Agent`, `sec-ch-ua*`, `accept-language` | the browser's own, replayed from the copied request, so requests look like that browser's |

Don't replay `accept-encoding`, `content-length`, `host`, `if-none-match` or HTTP/2 pseudo-headers
(`:authority` and the like); let the HTTP library handle those (`session.go`, `skipHeaders`).

## The login: cookies and tokens

Send the whole `Cookie` header as the browser had it. The cookies that matter:

| Cookie | What it is |
|---|---|
| `accessToken` | A JWT the API accepts as the login. Claims: `sub` = Target's guest id for the account, `sut` = `R` for a signed-in (registered) guest or `G` for an anonymous one, `exp`. |
| `refreshToken` | Opaque (`TGT.…`). Renews the access token. **It is replaced on every renewal, and the old one stops working.** |
| `idToken` | A JWT with the same `sub`. |
| others (`visitorId`, `login-session`, `_px*`, …) | Kept and sent along; harmless. |

Lifetimes seen: an access token from a password sign-in lasts **4 hours**; a renewed one lasts
**24 hours**. The `refreshToken` cookie is set to last 180 days.

**One holder per login.** Because the refresh token rotates, two programs (or a program and a
browser) can't keep renewing the same login: the first renewal kills the other's copy, which then
falls back to an anonymous guest token. Programs sharing a login on one machine must share one file
and take turns renewing it under a lock, re-reading the file first (`store.go`, `EnsureFresh`).

## Getting a login out of a browser

1. Open a private window (Chrome: Incognito, Ctrl+Shift+N) and sign in at target.com. A private
   window matters: the login must not stay in use in a browser that would renew it too.
2. Open target.com/orders, then DevTools (F12) → Network, filter `history`, and reload.
3. Right-click the `history` request that returned JSON (Chrome shows `{}`; skip the empty-box
   preflight `OPTIONS` request) → Copy → **Copy as cURL (bash)**.
4. Close the private window **without signing out**: signing out ends the login on Target's side.

The cURL command carries the cookies, the `x-api-key` and the browser's headers. Replay it once to
check it works before saving it (`target-cli set-session` does both). The account the login belongs
to is the `sub` claim of `accessToken`.

## Renewing the login without a browser

Target renews a login the way a browser's page load does:

```
GET https://www.target.com/orders
Cookie: <the whole cookie header, with the EXPIRED accessToken and the current refreshToken>
Accept: text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8
Sec-Fetch-Dest: document
Sec-Fetch-Mode: navigate
Sec-Fetch-Site: none
Upgrade-Insecure-Requests: 1
User-Agent, accept-language, sec-ch-ua, sec-ch-ua-mobile, sec-ch-ua-platform: the browser's
```

- **Don't follow redirects.** The new cookies come on the first response; a client without a cookie
  jar loses them on a redirect.
- Apply every `Set-Cookie` to the cookie header: replace values in place, add new names, drop
  cookies deleted with `Max-Age=0` or a past `Expires` (`refresh.go`, `mergeCookies`).
- **Check the result.** It worked only if the new `accessToken` expires later than the old one, has
  `sut` = `R`, and has the same `sub`. A guest token (`sut` = `G`) means the refresh token was no
  longer valid; nothing new means nothing was renewed. In either case keep the old cookies.
- **Save the new cookies at once.** The old refresh token is dead.
- **Renew only an expired token.** A page load with a valid access token doesn't renew it. A
  program about to start a run with a token close to expiry should wait until it has expired, then
  renew (`EnsureFresh`).

Ruled out on 2026-10-10: `gsp.target.com/…/token_validations` only echoes a valid token (401 for an
expired one, 400 without one); a page load without `accessToken` sets nothing.

## Pacing and bot protection

Target runs PerimeterX (HUMAN) bot protection. Spacing requests **3 to 5 seconds apart** (3 s plus
random jitter) drew no challenge in October 2026, at a few dozen requests per run.

A challenge looks like:

- an HTML response from an API endpoint, or
- a body containing `px-captcha`, `Press & Hold`, `perimeterx`, or `_pxAppId` (in a JSON answer), or
- HTTP 429.

On the renewal page load, ordinary target.com pages embed the PerimeterX script (and `_pxAppId`)
too, so there only `px-captcha` and `Press & Hold` count. A client that hits a challenge should
stop for an hour or more.

Other status codes: **401** or **403** means the login was rejected (403 can carry a "step-up"
code: Target wants the person to sign in again). **404** is an unknown order.

## Endpoints

All paths are on `https://api.target.com`. Lists are newest first, and page numbers start at 1.

| What | Request |
|---|---|
| Online order list | `/post_orders/v1/orders/history?page_number=1&page_size=10&order_purchase_type=ONLINE` |
| In-store purchase list | `/guest_order_aggregations/v1/order_history?page_number=1&page_size=10&order_purchase_type=STORE&pending_order=true&shipt_status=true` |
| One online order | `/post_orders/v1/{order_number}` |
| One in-store receipt | `/guest_order_aggregations/v1/{receipt_id}/store_order_details?subscription=false` |
| An online order's charges | `/post_order_invoices/v1/orders/{order_number}/invoices` |
| One charge | `/post_order_invoices/v1/orders/{order_number}/invoices/{invoice_id}` |

Some other projects list online orders with `guest_order_aggregations/v1/order_history` and
`order_purchase_type=ONLINE`; target.com's own orders page had switched to `post_orders` by 2026-10-09.
The invoice endpoints come from target.com's invoices page script (`target.com/orders/{id}/invoices`).

IDs: an online **order number** is digits (15 seen, e.g. `912000000000001`). An in-store **receipt
id** is four groups of four digits (`6000-1234-0000-0001`); the second group has matched the store
number. An **invoice id** is digits (17 seen).

Amounts are **strings** (`"12.34"`) in the in-store responses and **numbers** in the online and
invoice responses. Parse both, and treat `""` and `null` as 0.

### Online order list

```jsonc
{
  "total_orders": 6, "total_pages": 1,
  "request": {"page_number": 1, "page_size": 10, "order_purchase_type": "ONLINE"},
  "orders": [{
    "order_number": "912000000000001",
    "order_date": "2026-10-10T17:02:11.000Z",        // UTC
    "order_type": "Sales",
    "summary": {"grand_total": 64.18},
    "packages": [{                                   // one per shipment, pickup or delivery
      "fulfillment": {"fulfillment_type": "…", "status": {"key": "…", "date": "…"}},
      "order_lines": [{
        "order_line_key": "…", "quantity": 1, "original_quantity": 1, "line_type": "…",
        "item": {"tcin": "12345678", "description": "Gala Apples - 3lb Bag"}
      }]
    }]
  }]
}
```

No prices on the lines.

### In-store purchase list

```jsonc
{
  "guest_id": "…", "total_orders": 23, "total_pages": 3,
  "orders": [{
    "store_receipt_id": "6000-1234-0000-0001", "store_id": "1234",
    "placed_date": "2026-10-06T23:17:42-05:00",      // Central time, whatever the store's zone
    "order_purchase_type": "STORE", "order_type": "STORES",
    "summary": {"grand_total": "212.35"},
    "is_more_lines": false,
    "order_lines": [{"line_number": 1, "original_quantity": 2,
                     "item": {"tcin": "12345678", "description": "Wheat Crackers 9oz - Market Pantry&#8482;"}}]
  }]
}
```

No prices; only `original_quantity`. Only purchases linked to the person's Target Circle account
appear. Several logins that share a Circle account see the same receipts.

### One online order

```jsonc
{
  "order_number": "912000000000001", "order_date": "…Z", "order_type": "Sales",
  "summary": {
    "grand_total": 64.18, "total_product_price": 61.15, "total_taxes": 4.03,
    "total_adjustments": 1.20,                       // discounts, e.g. the Circle Card 5%
    "total_shipping_charges": 0, "total_regional_fees": 0.20,
    "adjustments": [{"promo_description": "…", "promo_value": 1.20}]
  },
  "payments": [{"payment_type": "MASTERCARD", "payment_subtype": "APPLEPAY",
                "guest_display_payment_type": "Mastercard", "amount": 64.18, "primary_tender": true}],
  "packages": [{
    "grouping_metadata": {"status": "STAT_ORDER_PICKED_UP", "status_code": "3700.003",
                          "fulfillment_type": "StorePickup", "fulfillment_method": "Curbside",
                          "cancellation": {}},  // a cancelled package: see Data quirks
    "fulfillment": {"status": {"key": "STAT_ORDER_PICKED_UP", "code": "3700.003", "date": "…Z"}},
    "shipment": {"shipment_number": "…", "receipt_id": "…"},
    "order_lines": [{
      "order_line_key": "…", "quantity": 1, "original_quantity": 1,
      "item": {"tcin": "…", "dpci": "…", "upc": "…", "description": "…",
               "unit_price": 12.99, "list_price": 12.99, "original_unit_price": 12.99,
               "product_classification": {"product_type_name": "TOYS", "product_subtype_name": "…"}}
    }]
  }]
}
```

### One in-store receipt

```jsonc
{
  "store_receipt_id": "6000-1234-0000-0001", "store_id": "1234",
  "order_purchase_date": "2026-09-24T14:51:08-05:00",
  "order_type": "STORES", "grand_total": "25.57",
  "summary": {
    "grand_total": "25.57", "total_product_price": "24.99", "total_taxes": "1.83",
    "total_adjustment": "1.25",
    "adjustments": [{"promo_description": "Target Circle Card 5%", "promo_value": "1.25"}]
  },
  "order_lines": [{
    "quantity": 1, "status": {"key": "STAT_STORE_PURCHASE"},
    "item": {"tcin": "…", "dpci": "…", "description": "…", "unit_price": "24.99", "list_price": "24.99",
             "product_classification": {"product_type_name": "TOYS", "product_subtype_name": "INDOOR TOYS",
                                        "merchandise_type_name": "…"}},
    "related_orders": [{"order_type": "…", "total_refunded_amount": "…"}]   // returns of this line
  }],
  "payment_transactions": [{"amount": "25.57", "payment_type": "TARGETDEBIT", "payment_sub_type": "NONE",
                            "payment_sub_type_value": "Target Circle Debit Card", "primary_tender": true}]
}
```

### An online order's charges

```jsonc
{"invoices": [
  {"id": "62000000000000001", "type": "SHIPMENT", "date": "2026-10-10T22:15:42.000Z", "amount": 41.27, "receipt_id": "…"},
  {"id": "62000000000000002", "type": "SHIPMENT", "date": "2026-10-10T23:01:10.000Z", "amount": 22.91, "receipt_id": "…"}
]}
```

`SHIPMENT` covers store pickups too. Refunds are `REFUND` invoices with a negative `amount` (a
returned item, or a bag fee refunded days later); they aren't charges. No other type was seen in two
years of one household's orders. An unknown order number answers 404 with
`{"code": 102, "message": "Resource not found", "field_errors": ["No orderDetails found for order …"]}`;
treat a 404 for an order not charged yet the same way, as no invoices.

### One charge

```jsonc
{
  "id": "62000000000000001", "type": "SHIPMENT", "date": "…Z", "status": "CLOSED",
  "total_amount": 41.27,                             // card charge + coupons + gift cards
  "discount": -1.20,
  "payments": [{"type": "TARGETDEBIT", "sub_type": "NONE", "sub_type_value": "…", "total_charged": 41.27}],
  "lines": [{
    "order_line_key": "…", "quantity": 1, "shipped_quantity": 1,
    "unit_price": 2.99, "discount": -0.15, "amount": 2.99,
    "effective_amount": 2.84,                        // after discounts, with its shipping and tax
    "total_tax": 0.00,
    "charges": [{"type": "PROMOTION", "name": "…", "value": -0.15, "level": "Order"}],
    "item": {"tcin": "…", "description": "…"}        // no product type here: take it from the order line
  }],
  "receipts": [{"type": "…", "receipt_id": "…"}]
}
```

A charge's `effective_amount`s add up to its `total_amount`.

## Matching orders to card charges

What shows up on a card or bank statement, which is what budgeting tools need to match:

**In store:** one charge per receipt, equal to the **card tenders** in `payment_transactions`.
`grand_total` can be more than that. Target lists these among the tenders, but they aren't charged
(`IsCardTender`):

| `payment_type` / subtype | What |
|---|---|
| `GENERALLEDGERADJUSTMENT` / `BAGDISCOUNT` ("Reusable Bag Discount") | a discount taken after the total, e.g. $0.15 |
| gift cards (`…GIFT…`), cash | not a card charge |

Promotions such as "Target Circle Card 5%" are in `summary.adjustments` and already taken off
`grand_total`.

**Online:** one charge per **invoice**, not per order, made when that part ships or is picked up.
That's often days and up to about two weeks after the order date. An order shipped in parts can be
charged several times, and the first shipment can be charged alone before the rest. Each charge
is the invoice's card payments: `total_amount` also counts these, which aren't charged:

| `type` / `sub_type` | What |
|---|---|
| `MANUFACTURERCOUPON` / `DIGITAL` ("Digital MFR Coupon") | a digital manufacturer coupon, e.g. $1.00 |
| gift cards | not a card charge |

Each card payment on an invoice is its own bank transaction: one invoice listed two payments on the
same debit card, and the bank shows both. An order or invoice paid entirely with gift cards
has no card charge at all.

**Don't take an online order's charge from its `payments`.** Target lists them net of later refunds:
a bag fee refunded days after the charge leaves the card amount below what the bank was charged.
They can also leave a tender out (a second gift card that only the invoice listed). Use the
invoices' card payments; without the invoice details, `grand_total` less the non-card tenders in
`payments` is what the card was charged for a single-charge order.

Checked on 2026-10-13 against the bank: of two years of one household's orders, 43 of 43 receipts
(card tenders), 29 of 29 per-shipment charges (invoice card payments) and 71 of 72 single-charge
online orders (`grand_total` less non-card tenders; the other was the two-payment invoice) matched
a bank transaction to the cent. 17 of 94 online orders were charged in parts.

**Free promotional gift cards** ("Promotional Email GiftCard $10", `line_indicators.free_gift`)
come in a package of their own (`fulfillment_type` `Digital`) and get an invoice of their own,
charged to the card like any other: $10 of the order's total is charged there, and the other
invoice is $10 less. The gift card line isn't counted in `total_product_price`.

Card tender types seen: `TARGETDEBIT` (Target Circle Debit Card), and `MASTERCARD` (subtype
`APPLEPAY` or `MasterCard`); other card brands presumably appear as their own types. Target Circle Debit Card purchases post to the bank account about two
days after the purchase.

**Fees:** the bag fee is an invoice line with description `PAPER_BAG` whose `order_line_key` isn't
on the order (its line `charges` say `Bag Fee`). Shipping shows up as a line charge of type
`SHIPPING`. Both are part of `effective_amount`.

## Data quirks

- **Descriptions are HTML-escaped** (`Good &#38; Gather&#8482;`). Decode the entities and strip
  any markup.
- **Missing catalog fields.** Target sometimes sends an item line without `description`, `dpci`,
  images or product type, even for a line that had them a minute earlier. The history entry
  usually still has the description for the same `tcin`. Otherwise try again later.
- **Cancelled items keep their quantity.** Items Target cancels (out of stock at the store, or a
  later date the guest declined) are moved to a package of their own whose
  `grouping_metadata.status` and `fulfillment.status.key` are `STAT_CANCELED` (code `9000`), with
  a reason in `cancellation.cancel_reason_code` (`CANCEL_REPROMTIMEEXCEEDED`,
  `GUEST_CANCEL_REPROMISE`, `CANCEL_SUBSTITUTED_QUANTITY`) on the package and its lines. Their
  `quantity` stays as ordered, and they aren't in `total_product_price` or charged: skip those
  packages. 15 of 94 online orders had one. Other package statuses seen: `STAT_ORDER_PICKED_UP`,
  `STAT_DELIVERED`, `STAT_ORDER_SHIPPED`, `STAT_SENT` (digital), `STAT_REFUND_ISSUED` (returned).
- **Quantities:** history entries in store have only `original_quantity`. A line with neither
  `quantity` nor `original_quantity` counts as 1.
- **$0 lines:** receipts list the paper bag as a $0.00 `PAPER_BAG` item.
- **Time zones:** online timestamps are UTC (`…Z`). In-store timestamps carry a **Central time**
  offset (`-05:00` / `-06:00`) even for stores elsewhere, so convert to the store's or the person's
  zone before taking the calendar day.
- **History vs receipt:** an in-store history entry lists the receipt's items, sometimes with one
  more line than the receipt itself.
- **History vs order:** when a manufacturer coupon paid part of an online order, the history
  entry's `grand_total` includes the coupon (it equals the invoices' `total_amount`s), while the
  order's own `grand_total` doesn't.
- **A cancelled order** keeps its lines (all in cancelled packages) and its `payments` (the
  authorization), with `grand_total` 0 and no invoices.

## Other projects

Projects that read Target orders, found 2026-10-09:

- [`michael-bachmann/lineitem`](https://github.com/michael-bachmann/lineitem), a browser extension
  for YNAB. It matches charges per invoice from the invoices page, and handles receipts that mix a
  purchase and a return, charges below the total, and the "step-up" re-sign-in.
- [`yonran/refreshmint`](https://github.com/yonran/refreshmint), field notes in
  `knowledge/sites/target/README.md`.
- [`DSado88/ledger`](https://github.com/DSado88/ledger) (`mcp/target-orders`, Rust).
- [`opentabs-dev/opentabs`](https://github.com/opentabs-dev/opentabs) (`plugins/target`).
- [`joshcanhelp/scrape`](https://github.com/joshcanhelp/scrape) (`target/`) and
  [`rheeloaded/paperpull`](https://github.com/rheeloaded/paperpull) (`apps/target`, receipts as PDFs).
