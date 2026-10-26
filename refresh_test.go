package target

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testJWT(sub, sut string, exp time.Time) string {
	payload := fmt.Sprintf(`{"sub":%q,"sut":%q,"exp":%d}`, sub, sut, exp.Unix())
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".c2ln"
}

// refreshServer answers like www.target.com/orders: it sets whatever cookies setCookies returns.
func refreshServer(t *testing.T, setCookies func(r *http.Request) []string, body string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var requests []*http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r)
		for _, c := range setCookies(r) {
			w.Header().Add("Set-Cookie", c)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func expiredSession() *Session {
	old := time.Now().Add(-8 * time.Hour)
	return &Session{
		Cookie:  "visitorId=V; accessToken=" + testJWT("1000", "R", old) + "; refreshToken=TGT.old; idToken=" + testJWT("1000", "R", old) + "; _px3=p",
		Headers: map[string]string{"user-agent": "TestBrowser/1.0", "accept": "application/json", "origin": "https://www.target.com"},
	}
}

func TestRefreshRenewsLogin(t *testing.T) {
	fresh := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	newAccess := testJWT("1000", "R", fresh)
	server, requests := refreshServer(t, func(*http.Request) []string {
		return []string{
			"accessToken=" + newAccess + "; Domain=target.com; Path=/; Secure; HttpOnly",
			"refreshToken=TGT.new; Domain=target.com; Path=/; Max-Age=15552000; Secure; HttpOnly",
			"idToken=" + testJWT("1000", "R", fresh) + "; Domain=target.com; Path=/",
			"_px3=; Max-Age=0; Path=/",
			"egsSessionId=E; Max-Age=3600",
		}
	}, `<html><script>window._pxAppId="PXGWPp4wUS"</script></html>`)

	session := expiredSession()
	client := NewClient(session, WithRefreshURL(server.URL+"/orders"), WithPacing(0, 0))
	require.NoError(t, client.Refresh(context.Background()))

	require.Len(t, *requests, 1)
	req := (*requests)[0]
	assert.Equal(t, http.MethodGet, req.Method)
	assert.Equal(t, "/orders", req.URL.Path)
	assert.Contains(t, req.Header.Get("Cookie"), "accessToken=", "the expired token goes along, as from a browser")
	assert.Contains(t, req.Header.Get("Cookie"), "refreshToken=TGT.old")
	assert.Equal(t, "TestBrowser/1.0", req.Header.Get("User-Agent"))
	assert.Equal(t, "document", req.Header.Get("Sec-Fetch-Dest"))
	assert.Empty(t, req.Header.Get("Origin"), "API-only headers are not sent with a page load")
	assert.Empty(t, req.Header.Get("X-Api-Key"))

	exp, ok := session.AccessTokenExpiry()
	require.True(t, ok)
	assert.Equal(t, fresh.Unix(), exp.Unix())
	value, _ := cookieValue(session.Cookie, "refreshToken")
	assert.Equal(t, "TGT.new", value, "the rotated refresh token must be kept")
	assert.True(t, strings.HasPrefix(session.Cookie, "visitorId=V; accessToken="+newAccess+"; refreshToken=TGT.new; idToken="), session.Cookie)
	assert.NotContains(t, session.Cookie, "_px3=", "a cookie deleted by Max-Age=0 is dropped")
	assert.Contains(t, session.Cookie, "egsSessionId=E")
	assert.False(t, session.RefreshedAt.IsZero())
}

func TestRefreshFailures(t *testing.T) {
	cases := []struct {
		name    string
		cookies []string
		body    string
		want    error
	}{
		{"guest login", []string{"accessToken=" + testJWT("9999", "G", time.Now().Add(24*time.Hour)), "refreshToken=TGT.guest"}, "<html></html>", ErrNotAuthenticated},
		{"other account", []string{"accessToken=" + testJWT("2000", "R", time.Now().Add(24*time.Hour))}, "<html></html>", ErrNotAuthenticated},
		{"no token", nil, "<html></html>", ErrNotAuthenticated},
		{"same token again", []string{"accessToken=" + testJWT("1000", "R", time.Now().Add(-9*time.Hour))}, "<html></html>", ErrNotAuthenticated},
		{"challenge", nil, `<html><div id="px-captcha"></div>Press &amp; Hold</html>`, ErrBlocked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := refreshServer(t, func(*http.Request) []string { return tc.cookies }, tc.body)
			session := expiredSession()
			before := session.Cookie
			err := NewClient(session, WithRefreshURL(server.URL), WithPacing(0, 0)).Refresh(context.Background())
			assert.ErrorIs(t, err, tc.want)
			assert.Equal(t, before, session.Cookie, "a failed renewal leaves the session alone")
		})
	}
}

func TestRefreshDoesNotFollowRedirects(t *testing.T) {
	fresh := time.Now().Add(24 * time.Hour)
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.SetCookie(w, &http.Cookie{Name: "accessToken", Value: testJWT("1000", "R", fresh)})
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer server.Close()
	session := expiredSession()
	require.NoError(t, NewClient(session, WithRefreshURL(server.URL), WithPacing(0, 0)).Refresh(context.Background()))
	assert.Equal(t, 1, hits)
}

func TestMergeCookies(t *testing.T) {
	now := time.Now()
	got := mergeCookies("a=1; b=2; c=3", []*http.Cookie{
		{Name: "b", Value: "20"},
		{Name: "c", MaxAge: -1},
		{Name: "d", Value: "4"},
		{Name: "e", Value: "5", Expires: now.Add(-time.Hour)},
	}, now)
	assert.Equal(t, "a=1; b=20; d=4", got)
	assert.Equal(t, "a=1; c=3", withoutCookie("a=1; accessToken=x; c=3", "accessToken"))
}
