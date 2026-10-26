package target

import (
	"context"
	"time"
)

// HistoryLister is what HistorySince pages through: a Client, or a stand-in in tests.
type HistoryLister interface {
	OrderHistory(ctx context.Context, purchaseType string, page, pageSize int) (*OrderHistoryResponse, error)
}

// HistorySince reads order history pages (newest first) until a page reaches back past since, the
// history ends, or maxPages pages have been read. complete is false if it stopped at maxPages with
// more pages left. The last page can hold orders older than since; callers filter by date.
func HistorySince(ctx context.Context, l HistoryLister, purchaseType string, since time.Time, pageSize, maxPages int) (orders []OrderSummary, complete bool, err error) {
	for page := 1; page <= maxPages; page++ {
		resp, err := l.OrderHistory(ctx, purchaseType, page, pageSize)
		if err != nil {
			return nil, false, err
		}
		orders = append(orders, resp.Orders...)
		if len(resp.Orders) < pageSize || (resp.TotalPages > 0 && page >= resp.TotalPages) {
			return orders, true, nil
		}
		if oldest := ParseTime(resp.Orders[len(resp.Orders)-1].Date()); !oldest.IsZero() && oldest.Before(since) {
			return orders, true, nil
		}
	}
	return orders, false, nil
}
