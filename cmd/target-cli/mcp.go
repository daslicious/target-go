package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	target "github.com/daslicious/target-go"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpRenewWindow: before a tool call, the login is renewed if the token has less than this left.
const mcpRenewWindow = 2 * time.Minute

const (
	transportStdio          = "stdio"
	transportStreamableHTTP = "streamable-http"
)

// accounts manages the saved logins the MCP server can use: every session-<name>.json in the
// session directory (discovered dynamically so logins added or updated via set-session take effect
// without restarting), or only the file given with -session / $TARGET_SESSION.
type accounts struct {
	app     *app
	mu      sync.Mutex
	clients map[string]*target.Client
}

func (a *app) newAccounts() *accounts {
	return &accounts{app: a, clients: map[string]*target.Client{}}
}

// discover returns the current saved login names and the default account name.
func (acc *accounts) discover() ([]string, string, error) {
	if acc.app.sessionFile != "" {
		name := statusOf(acc.app.sessionFile, &target.Session{}).Account
		return []string{name}, name, nil
	}
	files, err := filepath.Glob(filepath.Join(acc.app.sessionDir, "session-*.json"))
	if err != nil {
		return nil, "", err
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "session-"), ".json"))
	}
	slices.Sort(names)
	if len(names) == 0 {
		return nil, "", nil
	}
	def := acc.app.account
	if !slices.Contains(names, def) {
		def = names[0]
	}
	return names, def, nil
}

func (acc *accounts) path(name string) (string, error) {
	if acc.app.sessionFile != "" {
		return acc.app.sessionFile, nil
	}
	return target.SessionPath(acc.app.sessionDir, name)
}

// client returns the named login's client (the default for ""), renewed if needed.
// Caller must hold acc.mu.
func (acc *accounts) client(ctx context.Context, name string) (*target.Client, string, error) {
	names, def, err := acc.discover()
	if err != nil {
		return nil, name, err
	}
	if len(names) == 0 {
		return nil, name, fmt.Errorf("%w: no saved Target logins in %s (save one with target-cli set-session)", target.ErrNotAuthenticated, acc.app.sessionDir)
	}
	if name == "" {
		name = def
	}
	if !slices.Contains(names, name) {
		return nil, name, fmt.Errorf("no saved Target login %q (have: %s)", name, strings.Join(names, ", "))
	}
	client := acc.clients[name]
	if client == nil {
		path, err := acc.path(name)
		if err != nil {
			return nil, name, err
		}
		if client, err = target.Open(path, acc.app.opts...); err != nil {
			return nil, name, err
		}
		acc.clients[name] = client
	}
	if _, err := client.EnsureFresh(ctx, mcpRenewWindow); err != nil {
		return nil, name, err
	}
	return client, name, nil
}

type listOrdersInput struct {
	Account string `json:"account,omitempty" jsonschema:"which saved Target login to use; omit for the default"`
	Days    int    `json:"days,omitempty" jsonschema:"how many days back to list, 1 to 730 (default 30); ignored when since is set"`
	Since   string `json:"since,omitempty" jsonschema:"first day to list, YYYY-MM-DD"`
	Until   string `json:"until,omitempty" jsonschema:"last day to list, YYYY-MM-DD (default: today)"`
	Kind    string `json:"kind,omitempty" jsonschema:"online, store, or all (default)"`
}

type listOrdersOutput struct {
	Account  string           `json:"account"`
	Orders   []target.Summary `json:"orders"`
	Complete bool             `json:"complete" jsonschema:"false if older orders in the period were left out (page limit)"`
}

type getOrderInput struct {
	Account string `json:"account,omitempty" jsonschema:"which saved Target login to use; omit for the default"`
	ID      string `json:"id" jsonschema:"an online order number (digits) or an in-store receipt id (digit groups joined by dashes), from list_orders"`
}

type loginStatusInput struct {
	Account string `json:"account,omitempty" jsonschema:"one saved login; omit for all"`
}

type loginStatusOutput struct {
	Logins []loginStatus `json:"logins"`
}

// closedWorld marks a tool that doesn't reach target.com.
var closedWorld = false

func (acc *accounts) instructions() string {
	base := `Reads the user's own target.com order history: online orders, and in-store purchases linked to their Target Circle account.
Use list_orders to find orders (it has no prices), then get_order for one order's items, prices, payments and, for an online order, its card charges.
Requests to Target are paced 3-5 seconds apart: list_orders takes a few seconds per 10 orders, get_order 5-20 seconds, so fetch only the orders you need.`
	names, def, err := acc.discover()
	if err != nil || len(names) == 0 {
		return base + "\nNo Target logins are saved yet; use login_status to check once configured."
	}
	return fmt.Sprintf("%s\nSaved logins: %s (default %s). In-store purchases can show up under several logins that share a Target Circle account.", base, strings.Join(names, ", "), def)
}

// newMCPServer builds the MCP server. Tool calls are handled one at a time via acc.mu: Target
// paces requests anyway, and a client's session must not be renewed while another call uses it.
func (a *app) newMCPServer(acc *accounts) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "target-orders", Title: "Target orders", Version: version}, &mcp.ServerOptions{Instructions: acc.instructions()})

	readsTarget := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_orders",
		Title:       "List Target orders",
		Description: "Lists Target online orders and in-store purchases placed in a period, newest first, with their totals and item names (no prices).",
		Annotations: readsTarget,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listOrdersInput) (*mcp.CallToolResult, listOrdersOutput, error) {
		acc.mu.Lock()
		defer acc.mu.Unlock()
		opts, err := listOptions(cmp.Or(in.Days, 30), in.Since, in.Until, in.Kind, time.Now())
		if err != nil {
			return nil, listOrdersOutput{}, err
		}
		client, name, err := acc.client(ctx, in.Account)
		if err != nil {
			return nil, listOrdersOutput{}, toolError(err)
		}
		summaries, complete, err := client.Summaries(ctx, opts)
		if err != nil {
			return nil, listOrdersOutput{}, toolError(err)
		}
		if summaries == nil {
			summaries = []target.Summary{}
		}
		return nil, listOrdersOutput{Account: name, Orders: summaries, Complete: complete}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_order",
		Title:       "Get a Target order",
		Description: "Gets one Target online order or in-store receipt: items with prices and Target's product categories, totals, payments, and for an online order each card charge (an order shipped in parts can be charged once per shipment) with the lines it paid for.",
		Annotations: readsTarget,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getOrderInput) (*mcp.CallToolResult, *target.Purchase, error) {
		acc.mu.Lock()
		defer acc.mu.Unlock()
		if strings.TrimSpace(in.ID) == "" {
			return nil, nil, errors.New("id is required")
		}
		client, _, err := acc.client(ctx, in.Account)
		if err != nil {
			return nil, nil, toolError(err)
		}
		p, err := client.Purchase(ctx, strings.TrimSpace(in.ID))
		if err != nil {
			return nil, nil, toolError(err)
		}
		return nil, p, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "login_status",
		Title:       "Target login status",
		Description: "Shows the saved Target logins and when their access tokens expire, without contacting Target. An expired access token is renewed on the next call.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &closedWorld},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in loginStatusInput) (*mcp.CallToolResult, loginStatusOutput, error) {
		acc.mu.Lock()
		defer acc.mu.Unlock()
		names, _, err := acc.discover()
		if err != nil {
			return nil, loginStatusOutput{}, err
		}
		out := loginStatusOutput{Logins: []loginStatus{}}
		for _, name := range names {
			if in.Account != "" && in.Account != name {
				continue
			}
			path, err := acc.path(name)
			if err != nil {
				return nil, out, err
			}
			session, err := target.LoadSession(path)
			if err != nil {
				return nil, out, err
			}
			st := statusOf(path, session)
			st.Account = name
			out.Logins = append(out.Logins, st)
		}
		if in.Account != "" && len(out.Logins) == 0 {
			if len(names) == 0 {
				return nil, out, fmt.Errorf("no saved Target logins in %s (save one with target-cli set-session)", acc.app.sessionDir)
			}
			return nil, out, fmt.Errorf("no saved Target login %q (have: %s)", in.Account, strings.Join(names, ", "))
		}
		return nil, out, nil
	})
	return server
}

// toolError adds what to do about a login or bot-protection error.
func toolError(err error) error {
	switch {
	case errors.Is(err, target.ErrNotAuthenticated):
		return fmt.Errorf("%w. The saved Target login no longer works; the user must save a new one with target-cli set-session", err)
	case errors.Is(err, target.ErrBlocked):
		return fmt.Errorf("%w. Target's bot protection answered; wait an hour or more before trying again", err)
	}
	return err
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *app) logMCPRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.logger == nil || !a.logger.Enabled(r.Context(), slog.LevelDebug) {
			next.ServeHTTP(w, r)
			return
		}
		var rpcMethod, reqProto string
		if r.Body != nil {
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			r.Body.Close()
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
				var peek struct {
					Method string `json:"method"`
					Params struct {
						ProtocolVersion string `json:"protocolVersion"`
					} `json:"params"`
				}
				if json.Unmarshal(body, &peek) == nil {
					rpcMethod = peek.Method
					reqProto = peek.Params.ProtocolVersion
				}
			}
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		a.logger.Debug("mcp http request",
			"http_method", r.Method,
			"rpc_method", rpcMethod,
			"req_proto", reqProto,
			"hdr_proto", r.Header.Get("MCP-Protocol-Version"),
			"accept", r.Header.Get("Accept"),
			"has_req_session", r.Header.Get("Mcp-Session-Id") != "",
			"status", rec.status,
			"resp_ct", rec.Header().Get("Content-Type"),
			"has_resp_session", rec.Header().Get("Mcp-Session-Id") != "",
		)
	})
}

func (a *app) newMCPHTTPHandler(acc *accounts) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return a.newMCPServer(acc)
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		Logger:    a.logger,
	})
	mux.Handle("/mcp", a.logMCPRequest(mcpHandler))
	return mux
}

func (a *app) serveMCP(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	flags.SetOutput(a.stderr)
	transport := flags.String("transport", transportStdio, "transport: stdio or streamable-http")
	host := flags.String("host", "127.0.0.1", "listen host for streamable-http")
	port := flags.Int("port", 8000, "listen port for streamable-http")
	if err := flags.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if flags.NArg() != 0 {
		return usageError{"usage: target-cli mcp [-transport stdio|streamable-http] [-host ADDR] [-port PORT]"}
	}

	acc := a.newAccounts()
	names, def, err := acc.discover()
	if err != nil {
		return err
	}

	switch *transport {
	case transportStdio:
		if len(names) == 0 {
			return fmt.Errorf("%w: no saved Target logins in %s (save one with target-cli set-session)", target.ErrNotAuthenticated, a.sessionDir)
		}
		a.logger.Info("serving Target orders over MCP", "transport", transportStdio, "logins", strings.Join(names, ","), "default", def)
		return a.newMCPServer(acc).Run(ctx, &mcp.StdioTransport{})

	case transportStreamableHTTP:
		if *port < 1 || *port > 65535 {
			return usageError{fmt.Sprintf("port must be between 1 and 65535, not %d", *port)}
		}
		addr := net.JoinHostPort(*host, strconv.Itoa(*port))
		srv := &http.Server{
			Addr:              addr,
			Handler:           a.newMCPHTTPHandler(acc),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()
		a.logger.Info("serving Target orders over MCP", "transport", transportStreamableHTTP, "addr", addr, "logins", strings.Join(names, ","), "default", def)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil

	default:
		return usageError{fmt.Sprintf("transport must be %s or %s, not %q", transportStdio, transportStreamableHTTP, *transport)}
	}
}
