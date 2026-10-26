package target

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testClient(t *testing.T, handler http.HandlerFunc, opts ...ClientOption) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	session := &Session{Cookie: "visitorId=v1; accessToken=a1", APIKey: "browser-key", Headers: map[string]string{"user-agent": "TestBrowser/1.0"}}
	opts = append([]ClientOption{WithBaseURL(server.URL), WithPacing(0, 0)}, opts...)
	return NewClient(session, opts...)
}

func serveFile(t *testing.T, name string) http.HandlerFunc {
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}
}

func TestMoneyUnmarshal(t *testing.T) {
	cases := map[string]float64{`"12.34"`: 12.34, `12.34`: 12.34, `"$1,234.56"`: 1234.56, `""`: 0, `null`: 0, `"-3.10"`: -3.10}
	for in, want := range cases {
		var m Money
		require.NoError(t, json.Unmarshal([]byte(in), &m), in)
		assert.InDelta(t, want, float64(m), 1e-9, in)
	}
	var m Money
	assert.Error(t, json.Unmarshal([]byte(`"twelve"`), &m))
}

func TestOrderHistoryRequest(t *testing.T) {
	var got *http.Request
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		serveFile(t, "history_online.json")(w, r)
	})

	resp, err := client.OrderHistory(context.Background(), PurchaseOnline, 2, 10)
	require.NoError(t, err)
	require.Len(t, resp.Orders, 1)
	assert.Equal(t, "912002749053897", resp.Orders[0].ID())
	assert.InDelta(t, 35.67, float64(resp.Orders[0].Summary.GrandTotal), 1e-9)

	assert.Equal(t, "/post_orders/v1/orders/history", got.URL.Path)
	q := got.URL.Query()
	assert.Equal(t, "2", q.Get("page_number"))
	assert.Equal(t, "10", q.Get("page_size"))
	assert.Equal(t, "ONLINE", q.Get("order_purchase_type"))
	assert.Equal(t, "visitorId=v1; accessToken=a1", got.Header.Get("Cookie"))
	assert.Equal(t, "browser-key", got.Header.Get("X-Api-Key"))
	assert.Equal(t, "TestBrowser/1.0", got.Header.Get("User-Agent"))
	assert.Equal(t, "https://www.target.com", got.Header.Get("Origin"))
}

func TestDetailRequests(t *testing.T) {
	var paths []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.URL.Query().Get("subscription") == "false" {
			serveFile(t, "store_order.json")(w, r)
			return
		}
		serveFile(t, "online_order.json")(w, r)
	})
	ctx := context.Background()

	store, err := client.StoreOrder(ctx, "6032-2290-0172-8918")
	require.NoError(t, err)
	assert.Len(t, store.OrderLines, 4)
	online, err := client.OnlineOrder(ctx, "912002749053897")
	require.NoError(t, err)
	assert.Len(t, online.Packages, 2)

	assert.Equal(t, []string{
		"/guest_order_aggregations/v1/6032-2290-0172-8918/store_order_details?subscription=false",
		"/post_orders/v1/912002749053897",
	}, paths)

	_, err = client.OnlineOrder(ctx, "../orders")
	assert.Error(t, err)
	_, err = client.StoreOrder(ctx, "1234?x=1")
	assert.Error(t, err)
	assert.Len(t, paths, 2, "invalid ids must not reach the network")
}

func TestInvoiceRequests(t *testing.T) {
	var paths []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/post_order_invoices/v1/orders/912002800000001/invoices":
			serveFile(t, "split_invoices.json")(w, r)
		case "/post_order_invoices/v1/orders/912002800000001/invoices/2001":
			serveFile(t, "split_invoice_2001.json")(w, r)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":102,"message":"Resource not found"}`))
		}
	})
	ctx := context.Background()

	list, err := client.Invoices(ctx, "912002800000001")
	require.NoError(t, err)
	require.Len(t, list.Invoices, 3)
	invoice, err := client.Invoice(ctx, "912002800000001", "2001")
	require.NoError(t, err)
	assert.Len(t, invoice.Lines, 3)
	assert.InDelta(t, 25.82, float64(invoice.Payments[0].TotalCharged), 1e-9)

	list, err = client.Invoices(ctx, "912002800000009")
	require.NoError(t, err, "an order not charged yet has no invoices")
	assert.Empty(t, list.Invoices)
	_, err = client.Invoice(ctx, "912002800000001", "9999")
	assert.ErrorIs(t, err, ErrNotFound, "a missing invoice is an error")

	_, err = client.Invoices(ctx, "../x")
	assert.Error(t, err)
	_, err = client.Invoice(ctx, "912002800000001", "1/../2")
	assert.Error(t, err)
	assert.Equal(t, []string{
		"/post_order_invoices/v1/orders/912002800000001/invoices",
		"/post_order_invoices/v1/orders/912002800000001/invoices/2001",
		"/post_order_invoices/v1/orders/912002800000009/invoices",
		"/post_order_invoices/v1/orders/912002800000001/invoices/9999",
	}, paths, "invalid ids must not reach the network")
}

func TestDefaultAPIKey(t *testing.T) {
	var key string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("X-Api-Key")
		_, _ = w.Write([]byte(`{"orders":[]}`))
	}))
	defer server.Close()
	client := NewClient(&Session{Cookie: "a=b"}, WithBaseURL(server.URL), WithPacing(0, 0))
	_, err := client.OrderHistory(context.Background(), PurchaseStore, 1, 10)
	require.NoError(t, err)
	assert.Equal(t, DefaultAPIKey, key)
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		want        error
	}{
		{"expired login", 401, "application/json", `{"message":"Unauthorized"}`, ErrNotAuthenticated},
		{"forbidden json", 403, "application/json", `{"code":"step_up_required"}`, ErrNotAuthenticated},
		{"perimeterx page", 403, "text/html", `<html><div id="px-captcha"></div>Press &amp; Hold</html>`, ErrBlocked},
		{"challenge json", 200, "application/json", `{"appId":"PXGWPp4wUS","_pxAppId":"x"}`, ErrBlocked},
		{"rate limited", 429, "application/json", `{}`, ErrBlocked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := client.OrderHistory(context.Background(), PurchaseOnline, 1, 10)
			require.Error(t, err)
			assert.True(t, errors.Is(err, tc.want), "got %v", err)
		})
	}

	t.Run("server error is neither", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
		})
		_, err := client.OrderHistory(context.Background(), PurchaseOnline, 1, 10)
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrNotAuthenticated) || errors.Is(err, ErrBlocked))
		assert.Contains(t, err.Error(), "HTTP 500")
	})

	t.Run("alert text", func(t *testing.T) {
		assert.Contains(t, ErrNotAuthenticated.Error(), "target auth check failed")
	})
}

func TestCheckReplaysSourceURL(t *testing.T) {
	var got string
	status := http.StatusOK
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"anything":[1,2]}`))
	})
	ctx := context.Background()

	require.NoError(t, client.Check(ctx, "https://api.target.com/post_orders/v1/orders/history?page=1"))
	assert.Equal(t, "/post_orders/v1/orders/history?page=1", got)

	status = http.StatusUnauthorized
	assert.ErrorIs(t, client.Check(ctx, "https://api.target.com/post_orders/v1/orders/history"), ErrNotAuthenticated)

	got = ""
	for _, bad := range []string{"https://evil.example/x", "http://api.target.com/x", "https://api.target.com.evil.example/x", "::"} {
		assert.Error(t, client.Check(ctx, bad), bad)
	}
	assert.Empty(t, got, "non-Target URLs must not be requested")
}

func TestGet(t *testing.T) {
	var got []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"orders": [1]}`))
	})
	ctx := context.Background()

	body, err := client.Get(ctx, "/post_orders/v1/orders/history?page_number=1&page_size=10")
	require.NoError(t, err)
	assert.JSONEq(t, `{"orders":[1]}`, string(body), "the body comes back as Target sent it")
	_, err = client.Get(ctx, "https://api.target.com/post_orders/v1/912002800000001")
	require.NoError(t, err)
	assert.Equal(t, []string{"/post_orders/v1/orders/history?page_number=1&page_size=10", "/post_orders/v1/912002800000001"}, got)

	got = nil
	for _, bad := range []string{"post_orders/v1", "//evil.example/x", "/a/../b", "https://evil.example/x", "https://user@api.target.com/x", "http://api.target.com/x", "%zz"} {
		_, err := client.Get(ctx, bad)
		assert.Error(t, err, bad)
	}
	assert.Empty(t, got, "bad paths must not be requested")
}

func TestNoSession(t *testing.T) {
	client := NewClient(nil)
	_, err := client.OrderHistory(context.Background(), PurchaseOnline, 1, 10)
	assert.True(t, errors.Is(err, ErrNotAuthenticated))
}

func TestPacing(t *testing.T) {
	var times []time.Time
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		times = append(times, time.Now())
		_, _ = w.Write([]byte(`{"orders":[]}`))
	}, WithPacing(80*time.Millisecond, 0))
	for i := 0; i < 2; i++ {
		_, err := client.OrderHistory(context.Background(), PurchaseOnline, 1, 10)
		require.NoError(t, err)
	}
	require.Len(t, times, 2)
	assert.GreaterOrEqual(t, times[1].Sub(times[0]), 75*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.OrderHistory(ctx, PurchaseOnline, 1, 10)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestDumpDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dump")
	client := testClient(t, serveFile(t, "store_order.json"), WithDumpDir(dir))
	_, err := client.StoreOrder(context.Background(), "6032-2290-0172-8918")
	require.NoError(t, err)

	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Contains(t, files[0].Name(), "store_order_details")
	info, err := files[0].Info()
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
