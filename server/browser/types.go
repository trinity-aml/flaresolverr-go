package browser

import (
	"context"
	"log/slog"
	"strings"
)

type Config struct {
	BrowserPath         string
	DriverPath          string
	Headless            bool
	StartupUserAgent    string
	LogHTML             bool
	DebugLogging        bool
	DisableMedia        bool
	DriverCacheDir      string
	DriverAutoDownload  bool
	ChromeForTestingURL string
	// Timezone is a name like Europe/Berlin; empty means that of the system.
	Timezone string
	// Language is a tag like de-DE; empty means that of $LANG.
	Language string
	Logger   *slog.Logger
}

type Proxy struct {
	URL      string `json:"url,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// Key is the same for everything that means "no proxy".
func (p *Proxy) Key() Proxy {
	if p == nil || strings.TrimSpace(p.URL) == "" {
		return Proxy{}
	}
	return *p
}

type Cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path,omitempty"`
	Expires  float64 `json:"expires,omitempty"`
	Size     int64   `json:"size,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	Session  bool    `json:"session,omitempty"`
	SameSite string  `json:"sameSite,omitempty"`
}

type ChallengeResolutionResult struct {
	URL            string            `json:"url,omitempty"`
	Status         int               `json:"status,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Response       string            `json:"response,omitempty"`
	Cookies        []Cookie          `json:"cookies,omitempty"`
	UserAgent      string            `json:"userAgent,omitempty"`
	Screenshot     string            `json:"screenshot,omitempty"`
	TurnstileToken string            `json:"turnstile_token,omitempty"`
}

type Logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

type Request struct {
	URL               string   `json:"url,omitempty"`
	Method            string   `json:"method,omitempty"`
	PostData          string   `json:"postData,omitempty"`
	Cookies           []Cookie `json:"cookies,omitempty"`
	MaxTimeoutMS      int      `json:"maxTimeoutMs,omitempty"`
	ReturnOnlyCookies bool     `json:"returnOnlyCookies,omitempty"`
	ReturnScreenshot  bool     `json:"returnScreenshot,omitempty"`
	WaitInSeconds     int      `json:"waitInSeconds,omitempty"`
	DisableMedia      bool     `json:"disableMedia,omitempty"`
	TabsTillVerify    *int     `json:"tabsTillVerify,omitempty"`
	LogHTML           bool     `json:"logHtml,omitempty"`
	// Widget asks for a Turnstile token instead of the page at URL.
	Widget *Widget `json:"widget,omitempty"`
}

// Widget is a Turnstile widget as its page would render it.
type Widget struct {
	Sitekey string `json:"sitekey"`
	Action  string `json:"action,omitempty"`
	CData   string `json:"cData,omitempty"`
}

type Result struct {
	Result  *ChallengeResolutionResult
	Message string
}

type Client interface {
	UserAgent(context.Context) (string, error)
	Resolve(context.Context, Request) (*Result, error)
	Close() error
}
