package target

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultRefreshURL is the page whose load renews an expired login.
const DefaultRefreshURL = "https://www.target.com/orders"

// WithRefreshURL points Refresh at another server (tests).
func WithRefreshURL(u string) ClientOption { return func(c *Client) { c.refreshURL = u } }

// Refresh renews an expired access token the way a browser's page load does: it loads
// www.target.com/orders with the expired accessToken and a valid refreshToken, and keeps the new
// cookies only if they hold a signed-in token for the same account. Target renews only an expired
// token (see EnsureFresh). Anything else is reported as ErrNotAuthenticated or ErrBlocked, and the
// session is left alone.
//
// The refresh token rotates on renewal, and every other copy of the login stops renewing. A client
// made with Open re-reads its session file first and saves the renewed login there at once, under
// the file's lock; with NewClient, the caller must save the session right away.
func (c *Client) Refresh(ctx context.Context) error {
	unlock, err := c.lockSession(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := c.reload(); err != nil {
		return err
	}
	return c.renewAndSave(ctx)
}

// renew does the page load. What was ruled out on 2026-10-10: token_validations (gsp.target.com)
// only echoes a valid token, answers 401 to an expired one and 400 without one; a page load without
// accessToken sets nothing; a page load whose refresh token is no longer valid starts a guest
// session. What's left, and what renewed the browser at 20:36 that day, is the page load with the
// expired accessToken and a valid refreshToken.
func (c *Client) renew(ctx context.Context) error {
	if c.session == nil || c.session.Cookie == "" {
		return fmt.Errorf("%w: no saved Target session", ErrNotAuthenticated)
	}
	before := c.session.claims("accessToken")
	account := firstNonEmpty(before.Sub, c.session.claims("idToken").Sub)
	if err := c.pace(ctx); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.refreshURL, nil)
	if err != nil {
		return err
	}
	for _, name := range []string{"user-agent", "accept-language", "sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform", "dnt"} {
		if v := c.session.Headers[name]; v != "" {
			req.Header.Set(name, v)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", DefaultUserAgent)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("Cookie", c.session.Cookie)

	// Don't follow redirects: new cookies on a redirect response would be lost without a cookie jar.
	httpClient := *c.http
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("target: renewing login: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	var names []string
	for _, ck := range resp.Cookies() {
		names = append(names, ck.Name)
	}
	c.logger.Debug("target login renewal", "status", resp.StatusCode, "cookies", strings.Join(names, ","),
		"location", resp.Header.Get("Location"), "bytes", len(body))

	merged := mergeCookies(c.session.Cookie, resp.Cookies(), time.Now())
	after := (&Session{Cookie: merged}).claims("accessToken")
	switch {
	case after.Exp <= before.Exp && isPageChallenge(body):
		return fmt.Errorf("%w (HTTP %d renewing the login)", ErrBlocked, resp.StatusCode)
	case after.Exp <= before.Exp:
		return fmt.Errorf("%w: loading target.com (HTTP %d) did not renew the login", ErrNotAuthenticated, resp.StatusCode)
	case after.Sut != "R" || (account != "" && after.Sub != account):
		return fmt.Errorf("%w: the saved refresh token is no longer valid (Target answered with a guest login)", ErrNotAuthenticated)
	}
	c.session.Cookie = merged
	c.session.RefreshedAt = time.Now().UTC()
	return nil
}

// isPageChallenge spots PerimeterX's challenge page. Ordinary target.com pages embed the
// PerimeterX script (and its _pxAppId) too, so only the challenge's own markers count.
func isPageChallenge(body []byte) bool {
	lower := strings.ToLower(string(body[:min(len(body), 256<<10)]))
	return strings.Contains(lower, "px-captcha") || strings.Contains(lower, "press & hold")
}

// tokenClaims are the JWT claims Refresh checks: sub is the account, sut is "R" for a signed-in
// (registered) guest and "G" for an anonymous one.
type tokenClaims struct {
	Sub string `json:"sub"`
	Sut string `json:"sut"`
	Exp int64  `json:"exp"`
}

// claims decodes the payload of the JWT in the named cookie (without verifying it).
func (s *Session) claims(cookie string) tokenClaims {
	var c tokenClaims
	value, ok := cookieValue(s.Cookie, cookie)
	if !ok {
		return c
	}
	fields := strings.Split(value, ".")
	if len(fields) != 3 {
		return c
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(fields[1], "="))
	if err == nil {
		_ = json.Unmarshal(payload, &c)
	}
	return c
}

// AccessTokenExpiry reads the expiry of the accessToken cookie, a JWT that target.com's API accepts
// as the login. It reports false if there is no such cookie or it can't be read.
func (s *Session) AccessTokenExpiry() (time.Time, bool) {
	exp := s.claims("accessToken").Exp
	if exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(exp, 0), true
}

// Account returns the Target account (guest id) the login belongs to, from the accessToken or
// idToken cookie, or "" if neither can be read.
func (s *Session) Account() string {
	return firstNonEmpty(s.claims("accessToken").Sub, s.claims("idToken").Sub)
}

// SignedIn reports whether the access token is a signed-in one; Target hands out anonymous guest
// tokens too.
func (s *Session) SignedIn() bool {
	return s.claims("accessToken").Sut == "R"
}

func cookieValue(header, name string) (string, bool) {
	for _, part := range strings.Split(header, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && k == name {
			return v, true
		}
	}
	return "", false
}

func withoutCookie(header, name string) string {
	var kept []string
	for _, part := range strings.Split(header, ";") {
		part = strings.TrimSpace(part)
		if k, _, _ := strings.Cut(part, "="); part != "" && k != name {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "; ")
}

// mergeCookies applies Set-Cookie responses to a Cookie header: new values replace old ones in
// place, new names are appended, and deleted or expired cookies are dropped.
func mergeCookies(header string, set []*http.Cookie, now time.Time) string {
	type pair struct{ name, value string }
	var pairs []pair
	for _, part := range strings.Split(header, ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			pairs = append(pairs, pair{k, v})
		}
	}
	for _, c := range set {
		remove := c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now))
		found := false
		for i := 0; i < len(pairs); i++ {
			if pairs[i].name != c.Name {
				continue
			}
			found = true
			if remove {
				pairs = append(pairs[:i], pairs[i+1:]...)
				i--
			} else {
				pairs[i].value = c.Value
			}
		}
		if !found && !remove {
			pairs = append(pairs, pair{c.Name, c.Value})
		}
	}
	out := make([]string, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, p.name+"="+p.value)
	}
	return strings.Join(out, "; ")
}
