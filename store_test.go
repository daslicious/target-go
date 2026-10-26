package target

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rotatingServer answers like www.target.com/orders: a page load with the current refresh token
// gets a new 24-hour access token and a new refresh token; any other gets an anonymous guest login.
func rotatingServer(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	valid, hits := "TGT.old", 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		hits++
		fresh := time.Now().Add(24 * time.Hour)
		if !strings.Contains(r.Header.Get("Cookie"), "refreshToken="+valid+";") {
			http.SetCookie(w, &http.Cookie{Name: "accessToken", Value: testJWT("9999", "G", fresh)})
			return
		}
		valid = fmt.Sprintf("TGT.r%d", hits)
		http.SetCookie(w, &http.Cookie{Name: "accessToken", Value: testJWT("1000", "R", fresh)})
		http.SetCookie(w, &http.Cookie{Name: "refreshToken", Value: valid})
	}))
	t.Cleanup(server.Close)
	return server, func() int { mu.Lock(); defer mu.Unlock(); return hits }
}

func saveTestSession(t *testing.T, path string, exp time.Time) {
	t.Helper()
	cookie := "visitorId=V; accessToken=" + testJWT("1000", "R", exp) + "; refreshToken=TGT.old; idToken=x"
	require.NoError(t, SaveSession(path, &Session{Cookie: cookie, SavedAt: time.Now().UTC()}))
}

func openTest(t *testing.T, path, refreshURL string) *Client {
	t.Helper()
	c, err := Open(path, WithRefreshURL(refreshURL), WithPacing(0, 0), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	require.NoError(t, err)
	return c
}

func TestOpenMissingSession(t *testing.T) {
	_, err := Open(filepath.Join(t.TempDir(), "session-default.json"))
	assert.ErrorIs(t, err, ErrNotAuthenticated)
}

func TestEnsureFresh(t *testing.T) {
	ctx := context.Background()

	t.Run("a token good for minLeft is used as is", func(t *testing.T) {
		server, hits := rotatingServer(t)
		path := filepath.Join(t.TempDir(), "session-default.json")
		saveTestSession(t, path, time.Now().Add(20*time.Hour))
		renewed, err := openTest(t, path, server.URL).EnsureFresh(ctx, 15*time.Minute)
		require.NoError(t, err)
		assert.False(t, renewed)
		assert.Equal(t, 0, hits())
	})

	t.Run("an expired token is renewed and saved at once", func(t *testing.T) {
		server, hits := rotatingServer(t)
		path := filepath.Join(t.TempDir(), "session-default.json")
		saveTestSession(t, path, time.Now().Add(-time.Hour))
		client := openTest(t, path, server.URL)
		renewed, err := client.EnsureFresh(ctx, 15*time.Minute)
		require.NoError(t, err)
		assert.True(t, renewed)
		assert.Equal(t, 1, hits())

		saved, err := LoadSession(path)
		require.NoError(t, err)
		assert.Contains(t, saved.Cookie, "refreshToken=TGT.r1", "the rotated refresh token is on disk")
		assert.Equal(t, client.Session().Cookie, saved.Cookie)
		exp, ok := saved.AccessTokenExpiry()
		require.True(t, ok)
		assert.Greater(t, time.Until(exp), 23*time.Hour)
		assert.FileExists(t, path+".lock")
	})

	t.Run("a login another process renewed is picked up from the file", func(t *testing.T) {
		server, hits := rotatingServer(t)
		path := filepath.Join(t.TempDir(), "session-default.json")
		saveTestSession(t, path, time.Now().Add(-time.Hour))
		client := openTest(t, path, server.URL)
		saveTestSession(t, path, time.Now().Add(20*time.Hour)) // the other process
		renewed, err := client.EnsureFresh(ctx, 15*time.Minute)
		require.NoError(t, err)
		assert.False(t, renewed)
		assert.Equal(t, 0, hits())
		exp, _ := client.Session().AccessTokenExpiry()
		assert.Greater(t, time.Until(exp), 19*time.Hour)
	})

	t.Run("a token about to expire is waited out", func(t *testing.T) {
		server, hits := rotatingServer(t)
		path := filepath.Join(t.TempDir(), "session-default.json")
		saveTestSession(t, path, time.Now().Add(5*time.Minute))
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := openTest(t, path, server.URL).EnsureFresh(cancelled, 15*time.Minute)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 0, hits())
	})

	t.Run("clients racing to renew one file renew it once", func(t *testing.T) {
		server, hits := rotatingServer(t)
		path := filepath.Join(t.TempDir(), "session-default.json")
		saveTestSession(t, path, time.Now().Add(-time.Hour))
		clients := []*Client{openTest(t, path, server.URL), openTest(t, path, server.URL), openTest(t, path, server.URL)}
		var wg sync.WaitGroup
		errs := make([]error, len(clients))
		for i, c := range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = c.EnsureFresh(ctx, 15*time.Minute)
			}()
		}
		wg.Wait()
		for _, err := range errs {
			assert.NoError(t, err)
		}
		assert.Equal(t, 1, hits(), "the others must not renew with the used-up refresh token")
		for _, c := range clients {
			assert.Contains(t, c.Session().Cookie, "refreshToken=TGT.r1")
		}
	})
}

func TestRefreshWithSessionFile(t *testing.T) {
	ctx := context.Background()
	server, hits := rotatingServer(t)
	path := filepath.Join(t.TempDir(), "session-default.json")
	saveTestSession(t, path, time.Now().Add(-time.Hour))
	client := openTest(t, path, server.URL)
	require.NoError(t, client.Refresh(ctx))
	saved, err := LoadSession(path)
	require.NoError(t, err)
	assert.Contains(t, saved.Cookie, "refreshToken=TGT.r1")
	assert.False(t, saved.RefreshedAt.IsZero())

	// A renewal Target refuses (here: a refresh token already used up) leaves the file alone.
	require.NoError(t, SaveSession(path, &Session{Cookie: "accessToken=" + testJWT("1000", "R", time.Now().Add(-time.Hour)) + "; refreshToken=TGT.used; x=1"}))
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.ErrorIs(t, client.Refresh(ctx), ErrNotAuthenticated)
	assert.Equal(t, 2, hits())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

func TestRenewedButNotSaved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	server, _ := rotatingServer(t)
	dir := filepath.Join(t.TempDir(), "target")
	path := filepath.Join(dir, "session-default.json")
	saveTestSession(t, path, time.Now().Add(-time.Hour))
	require.NoError(t, os.WriteFile(path+".lock", nil, 0o600))
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, err := openTest(t, path, server.URL).EnsureFresh(context.Background(), time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "renewed the Target login but could not save it")
}

func TestNewClientRefreshKeepsSessionInMemory(t *testing.T) {
	server, hits := rotatingServer(t)
	session := &Session{Cookie: "accessToken=" + testJWT("1000", "R", time.Now().Add(-time.Hour)) + "; refreshToken=TGT.old; x=1"}
	client := NewClient(session, WithRefreshURL(server.URL), WithPacing(0, 0), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	renewed, err := client.EnsureFresh(context.Background(), time.Minute)
	require.NoError(t, err)
	assert.True(t, renewed)
	assert.Equal(t, 1, hits())
	assert.Contains(t, session.Cookie, "refreshToken=TGT.r1", "the caller's session is updated in place")
}
