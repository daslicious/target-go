package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	target "github.com/daslicious/target-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testJWT(sub, sut string, exp time.Time) string {
	payload := fmt.Sprintf(`{"sub":%q,"sut":%q,"exp":%d}`, sub, sut, exp.Unix())
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".c2ln"
}

// fakeTarget serves the library's synthetic fixtures like api.target.com, and renews logins like
// www.target.com/orders. status, if set, answers every API request instead.
type fakeTarget struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	paths    []string
	renewals int
	status   int
}

func newFakeTarget(t *testing.T) *fakeTarget {
	f := &fakeTarget{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

var fixtures = map[string]string{
	"/post_orders/v1/912002749053897":                                      "online_order.json",
	"/post_orders/v1/912002800000001":                                      "split_order.json",
	"/post_order_invoices/v1/orders/912002800000001/invoices":              "split_invoices.json",
	"/post_order_invoices/v1/orders/912002800000001/invoices/2001":         "split_invoice_2001.json",
	"/post_order_invoices/v1/orders/912002800000001/invoices/2002":         "split_invoice_2002.json",
	"/guest_order_aggregations/v1/6032-2290-0172-8918/store_order_details": "store_order.json",
}

func (f *fakeTarget) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/orders" {
		f.renewals++
		http.SetCookie(w, &http.Cookie{Name: "accessToken", Value: testJWT("1000", "R", time.Now().Add(24*time.Hour))})
		http.SetCookie(w, &http.Cookie{Name: "refreshToken", Value: fmt.Sprintf("TGT.r%d", f.renewals)})
		return
	}
	f.paths = append(f.paths, r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"message":"no"}`))
		return
	}
	name := fixtures[r.URL.Path]
	switch {
	case r.URL.Path == "/post_orders/v1/orders/history":
		name = "history_online.json"
	case r.URL.Path == "/guest_order_aggregations/v1/order_history":
		name = "history_store.json"
	case name == "":
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":102,"message":"Resource not found"}`))
		return
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	require.NoError(f.t, err)
	_, _ = w.Write(data)
}

func (f *fakeTarget) options() []target.ClientOption {
	return []target.ClientOption{target.WithBaseURL(f.server.URL), target.WithRefreshURL(f.server.URL + "/orders"), target.WithPacing(0, 0)}
}

// sessionDir saves a login for each account (token expiring at exp) and points TARGET_SESSION_DIR at it.
func sessionDir(t *testing.T, exp time.Time, accounts ...string) string {
	dir := filepath.Join(t.TempDir(), "target")
	for _, a := range accounts {
		path, err := target.SessionPath(dir, a)
		require.NoError(t, err)
		require.NoError(t, target.SaveSession(path, &target.Session{Cookie: "accessToken=" + testJWT("1000", "R", exp) + "; refreshToken=TGT.old; v=1", SavedAt: time.Now().UTC()}))
	}
	t.Setenv("TARGET_SESSION_DIR", dir)
	t.Setenv("TARGET_SESSION", "")
	return dir
}

func runCLI(t *testing.T, f *fakeTarget, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr, f.options()...)
	return code, stdout.String(), stderr.String()
}

func TestStatus(t *testing.T) {
	f := newFakeTarget(t)
	dir := sessionDir(t, time.Now().Add(3*time.Hour), "default", "partner")
	code, out, errOut := runCLI(t, f, "", "-account", "partner", "status")
	require.Equal(t, 0, code, errOut)
	var st loginStatus
	require.NoError(t, json.Unmarshal([]byte(out), &st))
	assert.Equal(t, "partner", st.Account)
	assert.Equal(t, filepath.Join(dir, "session-partner.json"), st.SessionFile)
	assert.Equal(t, "1000", st.TargetGuestID)
	assert.True(t, st.SignedIn)
	assert.False(t, st.AccessTokenExpired)
	assert.Empty(t, f.paths, "status doesn't contact Target")
}

func TestOrdersAndOrder(t *testing.T) {
	f := newFakeTarget(t)
	sessionDir(t, time.Now().Add(3*time.Hour), "default")

	code, out, errOut := runCLI(t, f, "", "orders", "-since", "2026-09-01", "-until", "2026-09-30")
	require.Equal(t, 0, code, errOut)
	var summaries []target.Summary
	require.NoError(t, json.Unmarshal([]byte(out), &summaries))
	require.Len(t, summaries, 3)
	assert.Equal(t, "6032-2290-0172-8918", summaries[0].ID)

	code, out, errOut = runCLI(t, f, "", "order", "912002800000001")
	require.Equal(t, 0, code, errOut)
	var p target.Purchase
	require.NoError(t, json.Unmarshal([]byte(out), &p))
	assert.Len(t, p.Charges, 2)
	assert.Contains(t, out, `"name": "LEGO City F1 Williams Racing & Haas F1 Race Cars 60464"`, "no HTML escaping")

	code, out, errOut = runCLI(t, f, "", "orders", "-since", "2026-09-01", "-type", "store", "-details")
	require.Equal(t, 1, code, "the return receipt has no details in the fake: "+errOut)
	var purchases []target.Purchase
	require.NoError(t, json.Unmarshal([]byte(out), &purchases))
	require.Len(t, purchases, 1, "the readable order is still printed")
	assert.Contains(t, errOut, "1 of 2 orders could not be read")
}

func TestRaw(t *testing.T) {
	f := newFakeTarget(t)
	sessionDir(t, time.Now().Add(3*time.Hour), "default")
	code, out, errOut := runCLI(t, f, "", "raw", "/post_orders/v1/912002749053897")
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, `"order_number": "912002749053897"`)

	code, _, _ = runCLI(t, f, "", "raw", "https://evil.example/x")
	assert.Equal(t, 1, code)
}

func TestCommandsRenewAnExpiredLogin(t *testing.T) {
	f := newFakeTarget(t)
	dir := sessionDir(t, time.Now().Add(-time.Hour), "default")
	code, _, errOut := runCLI(t, f, "", "order", "6032-2290-0172-8918")
	require.Equal(t, 0, code, errOut)
	assert.Equal(t, 1, f.renewals)
	saved, err := target.LoadSession(filepath.Join(dir, "session-default.json"))
	require.NoError(t, err)
	assert.Contains(t, saved.Cookie, "refreshToken=TGT.r1", "the rotated token is saved")
}

func TestSetSession(t *testing.T) {
	f := newFakeTarget(t)
	dir := sessionDir(t, time.Now(), "default")
	curl := `curl 'https://api.target.com/post_orders/v1/orders/history?page_number=1&page_size=10&order_purchase_type=ONLINE' \
  -H 'accept: application/json' \
  -b 'visitorId=V; accessToken=` + testJWT("2000", "R", time.Now().Add(4*time.Hour)) + `; refreshToken=TGT.fresh' \
  -H 'user-agent: TestBrowser/1.0' \
  -H 'x-api-key: browser-key'`

	code, out, errOut := runCLI(t, f, curl, "-account", "partner", "set-session")
	require.Equal(t, 0, code, errOut)
	path := filepath.Join(dir, "session-partner.json")
	assert.Contains(t, out, `"saved": "`+path+`"`)
	assert.Contains(t, out, `"target_guest_id": "2000"`)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	f.status = http.StatusUnauthorized
	code, _, errOut = runCLI(t, f, strings.Replace(curl, "TGT.fresh", "TGT.other", 1), "-account", "partner", "set-session")
	assert.Equal(t, exitLogin, code)
	assert.Contains(t, errOut, "not saved")
	saved, err := target.LoadSession(path)
	require.NoError(t, err)
	assert.Contains(t, saved.Cookie, "TGT.fresh", "a refused login doesn't replace the saved one")

	code, _, _ = runCLI(t, f, "hello", "set-session")
	assert.Equal(t, exitUsage, code)
}

func TestExitCodes(t *testing.T) {
	f := newFakeTarget(t)
	sessionDir(t, time.Now().Add(3*time.Hour), "default")
	code, _, errOut := runCLI(t, f, "", "-account", "nobody", "orders")
	assert.Equal(t, exitLogin, code)
	assert.Contains(t, errOut, "target auth check failed")

	f.status = http.StatusTooManyRequests
	code, _, _ = runCLI(t, f, "", "orders")
	assert.Equal(t, exitBlocked, code)

	for _, args := range [][]string{{}, {"frobnicate"}, {"orders", "-days", "0"}, {"orders", "-type", "mail"}, {"order"}, {"-nope"}} {
		code, _, _ = runCLI(t, f, "", args...)
		assert.Equal(t, exitUsage, code, "%v", args)
	}
}

func TestListOptions(t *testing.T) {
	now := time.Date(2026, 10, 11, 20, 0, 0, 0, time.Local)
	opts, err := listOptions(30, "", "", "all", now)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 9, 11, 0, 0, 0, 0, time.Local), opts.Since)
	assert.True(t, opts.Until.IsZero())
	assert.Empty(t, opts.Kinds)

	opts, err = listOptions(0, "2026-09-01", "2026-09-30", "online", now)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 9, 1, 0, 0, 0, 0, time.Local), opts.Since)
	assert.Equal(t, time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local), opts.Until, "until is inclusive")
	assert.Equal(t, []string{"online"}, opts.Kinds)

	for _, bad := range [][]string{{"", "", "x"}, {"9/1/2026", "", "all"}, {"", "tomorrow", "all"}} {
		_, err := listOptions(30, bad[0], bad[1], bad[2], now)
		assert.Error(t, err, "%v", bad)
	}
}

// connectMCP starts the MCP server over in-memory transports and returns a client session.
func connectMCP(t *testing.T, f *fakeTarget) *mcp.ClientSession {
	t.Helper()
	a := &app{stderr: &bytes.Buffer{}, account: "default", sessionDir: os.Getenv("TARGET_SESSION_DIR"), opts: f.options()}
	acc := a.newAccounts()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	_, err := a.newMCPServer(acc).Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool(t *testing.T, s *mcp.ClientSession, name string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	if out != nil && !res.IsError {
		data, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, out))
	}
	return res
}

func toolText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if text, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func TestMCPServer(t *testing.T) {
	f := newFakeTarget(t)
	sessionDir(t, time.Now().Add(3*time.Hour), "default", "partner")
	s := connectMCP(t, f)

	tools, err := s.ListTools(context.Background(), nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		assert.True(t, tool.Annotations.ReadOnlyHint, tool.Name)
	}
	assert.ElementsMatch(t, []string{"list_orders", "get_order", "login_status"}, names)
	assert.Contains(t, s.InitializeResult().Instructions, "Saved logins: default, partner (default default)")

	var list listOrdersOutput
	res := callTool(t, s, "list_orders", map[string]any{"since": "2026-09-01", "kind": "online", "account": "partner"}, &list)
	require.False(t, res.IsError, toolText(res))
	assert.Equal(t, "partner", list.Account)
	assert.True(t, list.Complete)
	require.Len(t, list.Orders, 1)
	assert.Equal(t, "912002749053897", list.Orders[0].ID)

	var p target.Purchase
	res = callTool(t, s, "get_order", map[string]any{"id": "912002800000001"}, &p)
	require.False(t, res.IsError, toolText(res))
	assert.Len(t, p.Charges, 2)
	assert.True(t, p.Charges[0].Lines[2].Fee)

	var status loginStatusOutput
	res = callTool(t, s, "login_status", map[string]any{}, &status)
	require.False(t, res.IsError, toolText(res))
	require.Len(t, status.Logins, 2)
	assert.Equal(t, "default", status.Logins[0].Account)

	res = callTool(t, s, "get_order", map[string]any{"id": "912002800000001", "account": "nobody"}, nil)
	assert.True(t, res.IsError)
	assert.Contains(t, toolText(res), "have: default, partner")

	res = callTool(t, s, "list_orders", map[string]any{"days": 9999}, nil)
	assert.True(t, res.IsError)

	f.status = http.StatusUnauthorized
	res = callTool(t, s, "list_orders", map[string]any{}, nil)
	assert.True(t, res.IsError)
	assert.Contains(t, toolText(res), "target-cli set-session")
}

func TestMCPHTTPServer(t *testing.T) {
	f := newFakeTarget(t)
	sessionDir(t, time.Now().Add(3*time.Hour), "default", "partner")

	a := &app{stderr: &bytes.Buffer{}, account: "default", sessionDir: os.Getenv("TARGET_SESSION_DIR"), opts: f.options()}
	acc := a.newAccounts()
	srv := httptest.NewServer(a.newMCPHTTPHandler(acc))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/health")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, f.paths, "/health does not contact Target")

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-http", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	var status loginStatusOutput
	res := callTool(t, session, "login_status", map[string]any{}, &status)
	require.False(t, res.IsError, toolText(res))
	require.Len(t, status.Logins, 2)

	var list listOrdersOutput
	res = callTool(t, session, "list_orders", map[string]any{"since": "2026-09-01", "kind": "online", "account": "partner"}, &list)
	require.False(t, res.IsError, toolText(res))
	assert.Equal(t, "partner", list.Account)
	require.Len(t, list.Orders, 1)
}

func TestMCPDynamicAccountDiscovery(t *testing.T) {
	f := newFakeTarget(t)
	dir := sessionDir(t, time.Now().Add(3*time.Hour))
	s := connectMCP(t, f)

	var status loginStatusOutput
	res := callTool(t, s, "login_status", map[string]any{}, &status)
	require.False(t, res.IsError, toolText(res))
	assert.Empty(t, status.Logins)

	res = callTool(t, s, "list_orders", map[string]any{}, nil)
	assert.True(t, res.IsError)
	assert.Contains(t, toolText(res), "target-cli set-session")

	// Save two accounts while the server is already running; both should be picked up immediately.
	for _, name := range []string{"alice", "bob"} {
		path, err := target.SessionPath(dir, name)
		require.NoError(t, err)
		require.NoError(t, target.SaveSession(path, &target.Session{
			Cookie:  "accessToken=" + testJWT("1000", "R", time.Now().Add(3*time.Hour)) + "; refreshToken=TGT.old; v=1",
			SavedAt: time.Now().UTC(),
		}))
	}

	res = callTool(t, s, "login_status", map[string]any{}, &status)
	require.False(t, res.IsError, toolText(res))
	require.Len(t, status.Logins, 2)
	assert.Equal(t, "alice", status.Logins[0].Account)
	assert.Equal(t, "bob", status.Logins[1].Account)

	var list listOrdersOutput
	res = callTool(t, s, "list_orders", map[string]any{"since": "2026-09-01", "kind": "online", "account": "bob"}, &list)
	require.False(t, res.IsError, toolText(res))
	assert.Equal(t, "bob", list.Account)
	require.Len(t, list.Orders, 1)
}

func TestMCPFlagsValidation(t *testing.T) {
	f := newFakeTarget(t)
	sessionDir(t, time.Now().Add(3*time.Hour), "default")
	for _, args := range [][]string{
		{"mcp", "-transport", "sse"},
		{"mcp", "-transport", "streamable-http", "-port", "0"},
		{"mcp", "-transport", "streamable-http", "-port", "70000"},
		{"mcp", "extra"},
	} {
		code, _, _ := runCLI(t, f, "", args...)
		assert.Equal(t, exitUsage, code, "%v", args)
	}
}
