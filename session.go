package target

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var validAccount = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// SessionPath returns <dir>/session-<account>.json; account defaults to "default".
func SessionPath(dir, account string) (string, error) {
	if account == "" {
		account = "default"
	}
	if !validAccount.MatchString(account) {
		return "", fmt.Errorf("invalid Target account name %q (letters, digits, - and _ only)", account)
	}
	return filepath.Join(dir, "session-"+account+".json"), nil
}

// LoadSession reads a saved session.
func LoadSession(path string) (*Session, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: no saved Target session at %s", ErrNotAuthenticated, path)
	}
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("reading Target session %s: %w", path, err)
	}
	return &s, nil
}

// SaveSession writes the session atomically with mode 0600 (it holds login cookies).
func SaveSession(path string, s *Session) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".session-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Request headers not worth replaying: the cookie and key are stored on their own, Go's transport
// negotiates compression itself, and the rest describe one particular request.
var skipHeaders = map[string]bool{
	"cookie": true, "x-api-key": true, "accept-encoding": true, "content-length": true,
	"content-type": true, "host": true, "if-none-match": true, "if-modified-since": true,
}

// ParseSession builds a Session from what a person copies out of Chrome DevTools: either a whole
// "Copy as cURL (bash)" of an api.target.com request (best: it carries the cookies, the x-api-key
// and the browser's headers) or just the Cookie header value.
func ParseSession(raw string, now time.Time) (*Session, error) {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "\r", ""))
	if raw == "" {
		return nil, errors.New("nothing pasted")
	}
	if !strings.HasPrefix(raw, "curl ") {
		cookie := strings.TrimSpace(raw)
		for _, prefix := range []string{"Cookie:", "cookie:"} {
			cookie = strings.TrimSpace(strings.TrimPrefix(cookie, prefix))
		}
		if !strings.Contains(cookie, "=") || strings.ContainsAny(cookie, "\n'") {
			return nil, errors.New("that is neither a 'Copy as cURL' command nor a Cookie header")
		}
		return &Session{Cookie: cookie, SavedAt: now}, nil
	}

	words, err := shellWords(raw)
	if err != nil {
		return nil, err
	}
	s := &Session{Headers: map[string]string{}, SavedAt: now}
	var rawURL string
	for i := 1; i < len(words); i++ {
		w := words[i]
		next := func() string {
			if i+1 < len(words) {
				i++
				return words[i]
			}
			return ""
		}
		switch {
		case w == "-H" || w == "--header":
			name, value, ok := strings.Cut(next(), ":")
			if !ok {
				continue
			}
			name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
			switch {
			case name == "cookie":
				s.Cookie = value
			case name == "x-api-key":
				s.APIKey = value
			case !skipHeaders[name] && !strings.HasPrefix(name, ":"):
				s.Headers[name] = value
			}
		case w == "-b" || w == "--cookie":
			s.Cookie = next()
		case w == "-A" || w == "--user-agent":
			s.Headers["user-agent"] = next()
		case w == "-e" || w == "--referer":
			s.Headers["referer"] = next()
		case w == "-X" || w == "--request" || w == "-d" || strings.HasPrefix(w, "--data") || w == "-u" || w == "--user":
			next()
		case strings.HasPrefix(w, "-"):
			// --compressed and other argument-less flags
		case rawURL == "":
			rawURL = w
		}
	}

	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("no URL found in the cURL command")
	}
	if host := u.Hostname(); host != "target.com" && !strings.HasSuffix(host, ".target.com") {
		return nil, fmt.Errorf("that request went to %s; copy one that goes to api.target.com", host)
	}
	if s.Cookie == "" {
		return nil, errors.New("the cURL command has no cookies; copy a request made while signed in")
	}
	if len(s.Headers) == 0 {
		s.Headers = nil
	}
	s.SourceURL = u.String()
	return s, nil
}

// shellWords splits a bash command line the way Chrome's "Copy as cURL (bash)" quotes it:
// '...' literal, $'...' with backslash escapes, "..." with backslash escapes, and backslash-newline
// line continuations.
func shellWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '\\' && i+1 < len(s) && s[i+1] == '\n':
			i++
		case ch == ' ' || ch == '\t' || ch == '\n':
			flush()
		case ch == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated ' quote in the cURL command")
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case ch == '$' && i+1 < len(s) && s[i+1] == '\'':
			j, err := readEscaped(s, i+2, '\'', &cur)
			if err != nil {
				return nil, err
			}
			i = j
			inWord = true
		case ch == '"':
			j, err := readEscaped(s, i+1, '"', &cur)
			if err != nil {
				return nil, err
			}
			i = j
			inWord = true
		case ch == '\\' && i+1 < len(s):
			cur.WriteByte(s[i+1])
			i++
			inWord = true
		default:
			cur.WriteByte(ch)
			inWord = true
		}
	}
	flush()
	return words, nil
}

// readEscaped copies s[start:] up to the closing quote into cur, resolving backslash escapes, and
// returns the index of the closing quote.
func readEscaped(s string, start int, quote byte, cur *strings.Builder) (int, error) {
	for j := start; j < len(s); j++ {
		switch s[j] {
		case quote:
			return j, nil
		case '\\':
			if j+1 < len(s) {
				j++
				switch s[j] {
				case 'n':
					cur.WriteByte('\n')
				case 't':
					cur.WriteByte('\t')
				default:
					cur.WriteByte(s[j])
				}
			}
		default:
			cur.WriteByte(s[j])
		}
	}
	return 0, fmt.Errorf("unterminated %c quote in the cURL command", quote)
}
