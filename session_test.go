package target

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var now = time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)

// Shaped like Chrome's "Copy as cURL (bash)" of an order-history request.
const chromeCurl = `curl 'https://api.target.com/guest_order_aggregations/v1/order_history?page_number=1&page_size=10&order_purchase_type=ONLINE&pending_order=true&shipt_status=true' \
  -H 'accept: application/json' \
  -H 'accept-language: en-US,en;q=0.9' \
  -H 'accept-encoding: gzip, deflate, br, zstd' \
  -b 'visitorId=0190ABC; accessToken=eyJhbGciOi.x.y; idToken=eyJ0eXAi; login-session=abc%3D%3D' \
  -H 'origin: https://www.target.com' \
  -H 'priority: u=1, i' \
  -H 'referer: https://www.target.com/orders' \
  -H $'sec-ch-ua: "Chromium";v="148", "Google Chrome";v="148", "Not\'A Brand";v="99"' \
  -H 'user-agent: Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36' \
  -H 'x-api-key: ff457966e64d5e877fdbad070f276d18ecec4a01'`

func TestParseChromeCurl(t *testing.T) {
	s, err := ParseSession(chromeCurl, now)
	require.NoError(t, err)
	assert.Equal(t, "visitorId=0190ABC; accessToken=eyJhbGciOi.x.y; idToken=eyJ0eXAi; login-session=abc%3D%3D", s.Cookie)
	assert.Equal(t, "ff457966e64d5e877fdbad070f276d18ecec4a01", s.APIKey)
	assert.Equal(t, "https://www.target.com/orders", s.Headers["referer"])
	assert.Equal(t, `"Chromium";v="148", "Google Chrome";v="148", "Not'A Brand";v="99"`, s.Headers["sec-ch-ua"])
	assert.Contains(t, s.Headers["user-agent"], "Chrome/148")
	assert.NotContains(t, s.Headers, "accept-encoding")
	assert.NotContains(t, s.Headers, "x-api-key")
	assert.Equal(t, now, s.SavedAt)
	assert.Equal(t, "https://api.target.com/guest_order_aggregations/v1/order_history?page_number=1&page_size=10&order_purchase_type=ONLINE&pending_order=true&shipt_status=true", s.SourceURL)
}

func TestParseCurlCookieHeader(t *testing.T) {
	s, err := ParseSession(`curl "https://api.target.com/post_orders/v1/912002749053897" -H "Cookie: a=1; b=2" -H "User-Agent: X" --compressed`, now)
	require.NoError(t, err)
	assert.Equal(t, "a=1; b=2", s.Cookie)
	assert.Equal(t, "X", s.Headers["user-agent"])
	assert.Empty(t, s.APIKey)
}

func TestParseCookieOnly(t *testing.T) {
	s, err := ParseSession("Cookie: visitorId=1; accessToken=2\n", now)
	require.NoError(t, err)
	assert.Equal(t, "visitorId=1; accessToken=2", s.Cookie)
	assert.Nil(t, s.Headers)
}

func TestParseSessionRejects(t *testing.T) {
	for name, raw := range map[string]string{
		"empty":       "  ",
		"other host":  `curl 'https://app.monarch.com/graphql' -b 'sessionid=1'`,
		"no cookies":  `curl 'https://api.target.com/post_orders/v1/1' -H 'accept: application/json'`,
		"lookalike":   `curl 'https://api.target.com.evil.example/x' -b 'a=1'`,
		"not cookies": "hello world",
		"open quote":  `curl 'https://api.target.com/x -b 'a=1`,
	} {
		_, err := ParseSession(raw, now)
		assert.Error(t, err, name)
	}
}

func TestAccessTokenExpiry(t *testing.T) {
	jwt := func(payload string) string {
		return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".c2ln"
	}
	s := &Session{Cookie: "visitorId=1; accessToken=" + jwt(`{"sub":"x","exp":1791600000}`) + "; idToken=2"}
	exp, ok := s.AccessTokenExpiry()
	require.True(t, ok)
	assert.Equal(t, int64(1791600000), exp.Unix())

	for _, cookie := range []string{"visitorId=1", "accessToken=notajwt", "accessToken=" + jwt(`{"sub":"x"}`), "accessToken=a.!!!.c"} {
		_, ok := (&Session{Cookie: cookie}).AccessTokenExpiry()
		assert.False(t, ok, cookie)
	}
}

func TestSessionSaveLoad(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "target")
	path, err := SessionPath(dir, "partner")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "session-partner.json"), path)

	_, err = LoadSession(path)
	assert.True(t, errors.Is(err, ErrNotAuthenticated), "missing session should read as a login problem")

	want := &Session{Cookie: "a=1", APIKey: "k", Headers: map[string]string{"user-agent": "X"}, SavedAt: now}
	require.NoError(t, SaveSession(path, want))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	got, err := LoadSession(path)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	def, err := SessionPath(dir, "")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "session-default.json"), def)
	_, err = SessionPath(dir, "../etc")
	assert.Error(t, err)
}
