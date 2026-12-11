// Command target-cli reads your own target.com order history and prints it as JSON, or serves it
// to AI assistants as an MCP server. See the README for setup.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	target "github.com/daslicious/target-go"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `target-cli reads your target.com orders and prints them as JSON.

Usage: target-cli [flags] <command> [arguments]

Commands:
  set-session          save a login: paste a DevTools "Copy as cURL" of an api.target.com
                       request on stdin; it is tested before it is saved
  status               show the saved login (no network)
  refresh              renew the login now (works once the access token has expired)
  orders [-days N | -since DAY] [-until DAY] [-type all|online|store] [-details]
                       list orders, newest first; -details adds items, prices, payments and
                       charges (one to four more requests per order)
  order ID             one online order (with its charges) or in-store receipt
  raw PATH             GET any api.target.com path and print Target's JSON as is
  mcp [-transport stdio|streamable-http] [-host ADDR] [-port PORT]
                       serve the orders to an AI assistant (MCP over stdio or Streamable HTTP)
  version              print the version

Flags:
  -session FILE        the saved login (default $TARGET_SESSION, else
                       $TARGET_SESSION_DIR/session-<account>.json)
  -account NAME        which saved login in $TARGET_SESSION_DIR (default "default"); that
                       directory defaults to ~/.config/target-go
  -dump DIR            also save every response Target sends under DIR
  -v                   log each request to stderr

The login renews itself when needed: the access token lasts 24 hours and is renewed with the
refresh token, which Target replaces on every renewal. So don't keep using the browser session
you copied it from: sign in to an Incognito window, copy the login, and close the window without
signing out. Requests are paced 3-5 seconds apart.

Exit status: 0 ok, 1 error, 2 usage, 3 login missing or no longer accepted, 4 blocked by Target's
bot protection.
`

const (
	exitError   = 1
	exitUsage   = 2
	exitLogin   = 3
	exitBlocked = 4
)

// cliRenewWindow: a command renews the login first if the token has less than this left.
const cliRenewWindow = 5 * time.Minute

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

type app struct {
	stdin       io.Reader
	stdout      io.Writer
	stderr      io.Writer
	logger      *slog.Logger
	sessionFile string // from -session or $TARGET_SESSION; "" means the account's file in sessionDir
	sessionDir  string
	account     string
	opts        []target.ClientOption
}

// run is main without the process: tests pass extra client options to point it at a fake Target.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, extra ...target.ClientOption) int {
	flags := flag.NewFlagSet("target-cli", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stderr, usage) }
	sessionFile := flags.String("session", "", "")
	account := flags.String("account", "", "")
	dumpDir := flags.String("dump", "", "")
	verbose := flags.Bool("v", false, "")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return exitUsage
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	a := &app{stdin: stdin, stdout: stdout, stderr: stderr, logger: slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))}
	a.opts = append([]target.ClientOption{target.WithLogger(a.logger)}, extra...)
	if *dumpDir != "" {
		a.opts = append(a.opts, target.WithDumpDir(*dumpDir))
	}
	a.sessionFile, a.account = *sessionFile, *account
	if a.sessionFile == "" && a.account == "" {
		a.sessionFile = os.Getenv("TARGET_SESSION")
	}
	if a.account == "" {
		a.account = "default"
	}
	a.sessionDir = os.Getenv("TARGET_SESSION_DIR")
	if a.sessionDir == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			a.sessionDir = filepath.Join(dir, "target-go")
		}
	}

	command, rest := flags.Arg(0), flags.Args()[1:]
	var err error
	switch command {
	case "set-session":
		err = a.setSession(ctx)
	case "status":
		err = a.status()
	case "refresh":
		err = a.refresh(ctx)
	case "orders":
		err = a.orders(ctx, rest)
	case "order":
		err = a.order(ctx, rest)
	case "raw":
		err = a.raw(ctx, rest)
	case "mcp":
		err = a.serveMCP(ctx, rest)
	case "version":
		_, err = fmt.Fprintln(stdout, "target-cli", version)
	case "help", "-h", "--help":
		flags.Usage()
	default:
		_, _ = fmt.Fprintf(stderr, "target-cli: unknown command %q\n\n", command)
		flags.Usage()
		return exitUsage
	}
	return a.exitCode(err)
}

func (a *app) exitCode(err error) int {
	var usageErr usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usageErr):
		_, _ = fmt.Fprintf(a.stderr, "target-cli: %v\n", err)
		return exitUsage
	case errors.Is(err, target.ErrNotAuthenticated):
		_, _ = fmt.Fprintf(a.stderr, "target-cli: %v\nSave a new login with: target-cli set-session (see target-cli help)\n", err)
		return exitLogin
	case errors.Is(err, target.ErrBlocked):
		_, _ = fmt.Fprintf(a.stderr, "target-cli: %v\nWait a while (an hour or more) before trying again.\n", err)
		return exitBlocked
	default:
		_, _ = fmt.Fprintf(a.stderr, "target-cli: %v\n", err)
		return exitError
	}
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

// sessionPath returns the session file for account ("" for the one chosen by the flags).
func (a *app) sessionPath(account string) (string, error) {
	if account == "" && a.sessionFile != "" {
		return a.sessionFile, nil
	}
	if account == "" {
		account = a.account
	}
	if a.sessionDir == "" {
		return "", errors.New("no session directory: set TARGET_SESSION_DIR or pass -session")
	}
	return target.SessionPath(a.sessionDir, account)
}

// open returns a client for the chosen login, renewed if its token is about to run out.
func (a *app) open(ctx context.Context) (*target.Client, error) {
	path, err := a.sessionPath("")
	if err != nil {
		return nil, err
	}
	client, err := target.Open(path, a.opts...)
	if err != nil {
		return nil, err
	}
	if _, err := client.EnsureFresh(ctx, cliRenewWindow); err != nil {
		return nil, err
	}
	return client, nil
}

func (a *app) print(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func (a *app) setSession(ctx context.Context) error {
	path, err := a.sessionPath("")
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(a.stdin, 1<<20))
	if err != nil {
		return err
	}
	session, err := target.ParseSession(string(raw), time.Now().UTC())
	if err != nil {
		return usageError{err.Error()}
	}

	// Test the login by replaying the request it was copied from, which target.com itself just made.
	client := target.NewClient(session, a.opts...)
	if session.SourceURL != "" {
		err = client.Check(ctx, session.SourceURL)
	} else {
		_, err = client.OrderHistory(ctx, target.PurchaseOnline, 1, 10)
	}
	if err != nil {
		return fmt.Errorf("not saved, Target refused the login: %w", err)
	}
	if err := target.SaveSession(path, session); err != nil {
		return err
	}

	out := struct {
		Saved string `json:"saved"`
		loginStatus
		Orders map[string]int `json:"orders_on_record"`
	}{Saved: path, loginStatus: statusOf(path, session), Orders: map[string]int{}}
	// Report whether the order lists still answer (their paths have changed before).
	for kind, purchaseType := range map[string]string{target.KindOnline: target.PurchaseOnline, target.KindStore: target.PurchaseStore} {
		history, err := client.OrderHistory(ctx, purchaseType, 1, 10)
		if err != nil {
			a.logger.Warn("the order list failed", "kind", kind, "error", err)
			continue
		}
		out.Orders[kind] = history.TotalOrders
	}
	return a.print(out)
}

// loginStatus describes a saved login without asking Target.
type loginStatus struct {
	Account            string `json:"account" jsonschema:"name of the saved login"`
	SessionFile        string `json:"session_file"`
	TargetGuestID      string `json:"target_guest_id,omitempty" jsonschema:"Target's id for the account"`
	SignedIn           bool   `json:"signed_in" jsonschema:"false for an anonymous guest login"`
	AccessTokenExpires string `json:"access_token_expires,omitempty"`
	AccessTokenExpired bool   `json:"access_token_expired" jsonschema:"an expired token is renewed on next use"`
	SavedAt            string `json:"saved_at,omitempty"`
	RefreshedAt        string `json:"refreshed_at,omitempty" jsonschema:"last renewal"`
}

func statusOf(path string, s *target.Session) loginStatus {
	st := loginStatus{
		Account:       strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "session-"), ".json"),
		SessionFile:   path,
		TargetGuestID: s.Account(),
		SignedIn:      s.SignedIn(),
		SavedAt:       formatTime(s.SavedAt),
		RefreshedAt:   formatTime(s.RefreshedAt),
	}
	exp, ok := s.AccessTokenExpiry()
	st.AccessTokenExpired = !ok || !exp.After(time.Now())
	if ok {
		st.AccessTokenExpires = formatTime(exp)
	}
	return st
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(time.RFC3339)
}

func (a *app) status() error {
	path, err := a.sessionPath("")
	if err != nil {
		return err
	}
	session, err := target.LoadSession(path)
	if err != nil {
		return err
	}
	return a.print(statusOf(path, session))
}

func (a *app) refresh(ctx context.Context) error {
	path, err := a.sessionPath("")
	if err != nil {
		return err
	}
	client, err := target.Open(path, a.opts...)
	if err != nil {
		return err
	}
	if err := client.Refresh(ctx); err != nil {
		return err
	}
	return a.print(statusOf(path, client.Session()))
}

func (a *app) orders(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("orders", flag.ContinueOnError)
	flags.SetOutput(a.stderr)
	days := flags.Int("days", 30, "how many days back")
	since := flags.String("since", "", "first day, YYYY-MM-DD (instead of -days)")
	until := flags.String("until", "", "last day, YYYY-MM-DD")
	kind := flags.String("type", "all", "all, online or store")
	details := flags.Bool("details", false, "read each order's items, prices, payments and charges")
	maxPages := flags.Int("max-pages", 10, "history pages to read per type (10 orders a page)")
	if err := flags.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	opts, err := listOptions(*days, *since, *until, *kind, time.Now())
	if err != nil {
		return usageError{err.Error()}
	}
	opts.MaxPages = *maxPages

	client, err := a.open(ctx)
	if err != nil {
		return err
	}
	summaries, complete, err := client.Summaries(ctx, opts)
	if err != nil {
		return err
	}
	if !complete {
		a.logger.Warn("stopped at the page limit; older orders in the period are missing (raise -max-pages)")
	}
	if !*details {
		if summaries == nil {
			summaries = []target.Summary{}
		}
		return a.print(summaries)
	}
	purchases := []*target.Purchase{}
	failed := 0
	for _, s := range summaries {
		p, err := client.Purchase(ctx, s.ID)
		if errors.Is(err, target.ErrNotAuthenticated) || errors.Is(err, target.ErrBlocked) || ctx.Err() != nil {
			return err
		}
		if err != nil {
			a.logger.Error("could not read order", "id", s.ID, "error", err)
			failed++
			continue
		}
		purchases = append(purchases, p)
	}
	if err := a.print(purchases); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d orders could not be read", failed, len(summaries))
	}
	return nil
}

// listOptions turns the orders flags (and list_orders arguments) into ListOptions. Days are local.
func listOptions(days int, since, until, kind string, now time.Time) (target.ListOptions, error) {
	var opts target.ListOptions
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	switch {
	case since != "":
		t, err := time.ParseInLocation("2006-01-02", since, time.Local)
		if err != nil {
			return opts, fmt.Errorf("bad since date %q (want YYYY-MM-DD)", since)
		}
		opts.Since = t
	case days < 1 || days > 730:
		return opts, fmt.Errorf("days must be between 1 and 730, not %d", days)
	default:
		opts.Since = today.AddDate(0, 0, -days)
	}
	if until != "" {
		t, err := time.ParseInLocation("2006-01-02", until, time.Local)
		if err != nil {
			return opts, fmt.Errorf("bad until date %q (want YYYY-MM-DD)", until)
		}
		opts.Until = t.AddDate(0, 0, 1)
	}
	switch kind {
	case "", "all":
	case target.KindOnline, target.KindStore:
		opts.Kinds = []string{kind}
	default:
		return opts, fmt.Errorf("type must be all, online or store, not %q", kind)
	}
	return opts, nil
}

func (a *app) order(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError{"usage: target-cli order ID (an order number, or a receipt id like 1234-5678-9012-3456)"}
	}
	client, err := a.open(ctx)
	if err != nil {
		return err
	}
	p, err := client.Purchase(ctx, args[0])
	if err != nil {
		return err
	}
	return a.print(p)
}

func (a *app) raw(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError{"usage: target-cli raw PATH (e.g. /post_orders/v1/orders/history?page_number=1&page_size=10&order_purchase_type=ONLINE)"}
	}
	client, err := a.open(ctx)
	if err != nil {
		return err
	}
	body, err := client.Get(ctx, args[0])
	if err != nil {
		return err
	}
	var out json.RawMessage = body
	return a.print(out)
}
