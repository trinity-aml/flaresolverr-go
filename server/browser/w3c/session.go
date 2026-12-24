// Package w3c implements the raw W3C WebDriver protocol over HTTP.
//
// Both driver-based backends (chromedriver and geckodriver) speak the same
// protocol, and used to carry byte-identical copies of every call in this file.
// They differed only in the receiver type, one error-message prefix and a couple
// of local variable names — which is how the two copies drifted into having
// different timeout policies and a missing backoff clamp on one side.
//
// No Selenium client library is used; this is the whole client.
package w3c

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
	"time"
)

// Session is a live WebDriver session on one driver process.
//
// It is not safe for concurrent use; both backends already serialize their
// calls behind the browser-level mutex.
// CommandBackstop bounds a single WebDriver command as a **last resort**, not
// as the operative deadline.
//
// Every command already carries the caller's context (see Session.Do, which
// uses http.NewRequestWithContext), and that context is derived from the
// request's maxTimeout. A shorter timeout on the http.Client is a second
// deadline that knows nothing about maxTimeout and fires first, which makes the
// caller's budget unreachable.
//
// Both backends used to hardcode 30s here. On a loaded machine a single
// navigation to a Cloudflare challenge page with a headed browser routinely
// takes longer than that, so the solve was killed at 30s even though the client
// had allowed 90s. Measured on a production jacred box: **665 of these in 24
// hours**, concentrated on the three Cloudflare-gated trackers (rutracker 144,
// bitru 127, kinozal 50), each one surfacing as
// `The browser stopped responding after N seconds, well inside the 90-second
// maxTimeout` — a message that was literally true and whose cause was this
// constant. The histogram of N had a spike at exactly 30.0, which is the
// signature of this timeout firing on the first command of a solve.
//
// The invariant: this must stay comfortably above the largest maxTimeout any
// client sets, so that it never pre-empts the real budget. It exists only so a
// caller that somehow passes a context without a deadline cannot hang forever.
const CommandBackstop = 5 * time.Minute

// NewHTTPClient builds the HTTP client a Session should use. Prefer it over
// constructing one inline, so the backstop above has one definition rather than
// one per backend.
func NewHTTPClient() *http.Client {
	return &http.Client{Timeout: CommandBackstop}
}

type Session struct {
	HTTP    *http.Client
	BaseURL string
	ID      string

	// ErrPrefix labels protocol-level errors so a message names the driver that
	// produced it ("webdriver" / "geckodriver").
	ErrPrefix string
}

// DriverError is an error reply from the driver. Error() returns the driver's
// own message unchanged; Code carries the W3C error code alongside it so a
// caller can tell an expected outcome ("no such element" for a selector that
// matched nothing) from a genuine failure.
type DriverError struct {
	Code    string
	Message string
}

func (e *DriverError) Error() string { return e.Message }

// HasCode reports whether err is a DriverError carrying the given W3C code.
func HasCode(err error, code string) bool {
	var driverErr *DriverError
	return errors.As(err, &driverErr) && driverErr.Code == code
}

// Do issues a WebDriver command and unwraps the {"value": ...} envelope.
func (s *Session) Do(ctx context.Context, method, path string, payload any) (json.RawMessage, string, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, "", err
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, s.BaseURL+path, body)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}

	var envelope struct {
		Value     json.RawMessage `json:"value"`
		SessionID string          `json:"sessionId"`
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &envelope); err != nil {
			if resp.StatusCode >= 400 {
				return nil, "", fmt.Errorf("%s http %d: %s", s.ErrPrefix, resp.StatusCode, strings.TrimSpace(string(data)))
			}
			return nil, "", err
		}
	}

	if resp.StatusCode >= 400 {
		var wdErr struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if len(envelope.Value) > 0 && json.Unmarshal(envelope.Value, &wdErr) == nil {
			code := strings.TrimSpace(wdErr.Error)
			switch {
			case strings.TrimSpace(wdErr.Message) != "":
				return nil, envelope.SessionID, &DriverError{Code: code, Message: wdErr.Message}
			case code != "":
				// Firefox answers "no such shadow root" with an empty message,
				// so the code alone has to carry the reply.
				return nil, envelope.SessionID, &DriverError{
					Code:    code,
					Message: fmt.Sprintf("%s http %d: %s", s.ErrPrefix, resp.StatusCode, code),
				}
			}
		}
		return nil, envelope.SessionID, fmt.Errorf("%s http %d", s.ErrPrefix, resp.StatusCode)
	}

	return envelope.Value, envelope.SessionID, nil
}

// Path builds a session-scoped endpoint path.
func (s *Session) Path(path string) string {
	return "/session/" + s.ID + path
}

// Delete asks the driver to quit the browser. Callers should pass a bounded
// context: a wedged driver would otherwise stall teardown for the full client
// timeout, once per session.
func (s *Session) Delete(ctx context.Context) {
	if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.BaseURL) == "" {
		return
	}
	_, _, _ = s.Do(ctx, http.MethodDelete, s.Path(""), nil)
	s.ID = ""
}

// Status probes the driver's readiness endpoint (no session required).
func (s *Session) Status(ctx context.Context) error {
	_, _, err := s.Do(ctx, http.MethodGet, "/status", nil)
	return err
}

// WrapExpression turns a JS expression into the function body /execute/sync
// expects.
func WrapExpression(script string) string {
	script = strings.TrimSpace(script)
	script = strings.TrimSuffix(script, ";")
	if script == "" {
		return "return null"
	}
	return "return (" + script + ")"
}

func (s *Session) Execute(ctx context.Context, script string, args ...any) (json.RawMessage, error) {
	if args == nil {
		args = []any{}
	}
	raw, _, err := s.Do(ctx, http.MethodPost, s.Path("/execute/sync"), map[string]any{
		"script": WrapExpression(script),
		"args":   args,
	})
	return raw, err
}

// Evaluate stores the JSON value of a JavaScript expression in out.
func (s *Session) Evaluate(ctx context.Context, expression string, out any) error {
	raw, err := s.Execute(ctx, expression)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (s *Session) ExecuteString(ctx context.Context, script string) (string, error) {
	raw, err := s.Execute(ctx, script)
	if err != nil {
		return "", err
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	return value, nil
}

func (s *Session) ExecuteBool(ctx context.Context, script string) (bool, error) {
	raw, err := s.Execute(ctx, script)
	if err != nil {
		return false, err
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, err
	}
	return value, nil
}

func (s *Session) Title(ctx context.Context) (string, error) {
	return s.getString(ctx, "/title")
}

func (s *Session) URL(ctx context.Context) (string, error) {
	return s.getString(ctx, "/url")
}

// Screenshot returns a base64-encoded PNG of the viewport.
func (s *Session) Screenshot(ctx context.Context) (string, error) {
	return s.getString(ctx, "/screenshot")
}

func (s *Session) getString(ctx context.Context, path string) (string, error) {
	raw, _, err := s.Do(ctx, http.MethodGet, s.Path(path), nil)
	if err != nil {
		return "", err
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	return value, nil
}

// WindowHandles lists the session's open top-level browsing contexts — every
// tab and window. A `request.get` navigates one of them; anything else in the
// list was opened by the page and nobody is going to close it.
func (s *Session) WindowHandles(ctx context.Context) ([]string, error) {
	raw, _, err := s.Do(ctx, http.MethodGet, s.Path("/window/handles"), nil)
	if err != nil {
		return nil, err
	}
	var handles []string
	if err := json.Unmarshal(raw, &handles); err != nil {
		return nil, err
	}
	return handles, nil
}

// WindowHandle returns the handle of the context commands currently go to.
func (s *Session) WindowHandle(ctx context.Context) (string, error) {
	return s.getString(ctx, "/window")
}

// SwitchToWindow points subsequent commands at a different tab or window.
func (s *Session) SwitchToWindow(ctx context.Context, handle string) error {
	_, _, err := s.Do(ctx, http.MethodPost, s.Path("/window"), map[string]any{"handle": handle})
	return err
}

// CloseWindow closes the current context. WebDriver leaves the session with no
// current context afterwards, so the caller must switch to a surviving handle
// before issuing anything else — see sweepStrayWindows.
func (s *Session) CloseWindow(ctx context.Context) error {
	_, _, err := s.Do(ctx, http.MethodDelete, s.Path("/window"), nil)
	return err
}

func (s *Session) HTML(ctx context.Context) (string, error) {
	return s.ExecuteString(ctx, `document.documentElement ? document.documentElement.outerHTML : ''`)
}

func (s *Session) SelectorExists(ctx context.Context, selector string) (bool, error) {
	return s.ExecuteBool(ctx, fmt.Sprintf(`document.querySelector(%q) !== null`, selector))
}

// Navigate loads a URL. The caller is responsible for building data: URLs for
// POST replay.
func (s *Session) Navigate(ctx context.Context, targetURL string) error {
	_, _, err := s.Do(ctx, http.MethodPost, s.Path("/url"), map[string]any{"url": targetURL})
	return err
}

type wdCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	SameSite string  `json:"sameSite"`
	Expiry   float64 `json:"expiry"`
}

// Cookies returns the jar for the current origin.
//
// The endpoint is origin-scoped: called while the browser still sits on a
// data: URL it returns an empty jar, which is why resolve() must navigate and
// settle before reading cookies.
func (s *Session) Cookies(ctx context.Context) ([]browserpkg.Cookie, error) {
	raw, _, err := s.Do(ctx, http.MethodGet, s.Path("/cookie"), nil)
	if err != nil {
		return nil, err
	}

	var entries []wdCookie
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}

	result := make([]browserpkg.Cookie, 0, len(entries))
	for _, entry := range entries {
		result = append(result, browserpkg.Cookie{
			Name:     entry.Name,
			Value:    entry.Value,
			Domain:   entry.Domain,
			Path:     entry.Path,
			HTTPOnly: entry.HTTPOnly,
			Secure:   entry.Secure,
			SameSite: entry.SameSite,
			Expires:  entry.Expiry,
		})
	}
	return result, nil
}

// SetCookies installs cookies for the origin of rawURL, one call per cookie as
// the protocol requires.
func (s *Session) SetCookies(ctx context.Context, rawURL string, cookies []browserpkg.Cookie) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	domain := parsed.Hostname()
	secure := strings.EqualFold(parsed.Scheme, "https")

	for _, cookie := range cookies {
		if cookie.Name == "" {
			continue
		}
		payload := map[string]any{
			"name":     cookie.Name,
			"value":    cookie.Value,
			"path":     browserpkg.FirstCookiePath(cookie.Path),
			"domain":   browserpkg.FirstNonEmpty(cookie.Domain, domain),
			"secure":   cookie.Secure || secure,
			"httpOnly": cookie.HTTPOnly,
		}
		if strings.TrimSpace(cookie.SameSite) != "" {
			payload["sameSite"] = cookie.SameSite
		}
		if cookie.Expires > 0 {
			payload["expiry"] = int64(cookie.Expires)
		}
		if _, _, err := s.Do(ctx, http.MethodPost, s.Path("/cookie"), map[string]any{"cookie": payload}); err != nil {
			return err
		}
	}
	return nil
}

// FreeLocalPort reserves an ephemeral port for a driver process to bind.
func FreeLocalPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}
