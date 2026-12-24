package flaresolverr

import (
	"context"
	"errors"
	"fmt"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
)

const defaultMaxTimeoutMS = 60000

type Service struct {
	cfg      Config
	logger   Logger
	sessions *sessionStore
	factory  browserFactory
	cfgMu    sync.RWMutex

	clearances *clearanceCache
	clients    forwardClients

	userAgentMu sync.Mutex
	userAgent   string
}

type Logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

func NewService(cfg Config) *Service {
	return newService(cfg, &defaultBrowserFactory{})
}

func newService(cfg Config, factory browserFactory) *Service {
	cfg = PrepareConfig(cfg)
	service := &Service{
		cfg:        cfg,
		logger:     cfg.Logger,
		factory:    factory,
		clearances: newClearanceCache(),
	}
	service.sessions = newSessionStore(cfg, factory)
	return service
}

func (s *Service) Close() error {
	s.sessions.destroyAll()
	s.clients.close()
	return nil
}

func (s *Service) ApplyConfig(cfg Config) {
	cfg = PrepareConfig(cfg)

	s.cfgMu.Lock()
	s.cfg = cfg
	s.logger = cfg.Logger
	s.cfgMu.Unlock()

	s.sessions.applyConfig(cfg)
	s.sessions.destroyAll()
	// They are bound to the user agent, which another browser may not have.
	s.clearances.clear()

	s.userAgentMu.Lock()
	s.userAgent = ""
	s.userAgentMu.Unlock()
}

func (s *Service) Index(ctx context.Context) IndexResponse {
	cfg := s.currentConfig()
	return IndexResponse{
		Msg:       "FlareSolverr is ready!",
		Version:   cfg.Version,
		UserAgent: s.getUserAgent(ctx),
	}
}

func (s *Service) Health(context.Context) HealthResponse {
	return HealthResponse{Status: StatusOK}
}

func (s *Service) ControllerV1(ctx context.Context, req *V1Request) (V1Response, int) {
	start := time.Now().UnixMilli()
	logger := s.currentLogger()

	res, err := s.handleV1(ctx, req)
	statusCode := 200
	if err != nil {
		res = V1Response{
			Status:  StatusError,
			Message: "Error: " + err.Error(),
		}
		statusCode = 500
		logger.Error("request failed", "err", err)
	}

	res.StartTimestamp = start
	res.EndTimestamp = time.Now().UnixMilli()
	res.Version = s.currentConfig().Version
	return res, statusCode
}

func (s *Service) handleV1(ctx context.Context, req *V1Request) (V1Response, error) {
	logger := s.currentLogger()
	if req == nil {
		return V1Response{}, errors.New("Request body is mandatory.")
	}
	if req.Cmd == "" {
		return V1Response{}, errors.New("Request parameter 'cmd' is mandatory.")
	}
	if req.Headers != nil {
		logger.Warn("request parameter 'headers' was removed in FlareSolverr v2")
	}
	if req.UserAgent != "" {
		logger.Warn("request parameter 'userAgent' was removed in FlareSolverr v2")
	}
	if req.MaxTimeout < 1 {
		req.MaxTimeout = defaultMaxTimeoutMS
	}

	switch req.Cmd {
	case "sessions.create":
		return s.cmdSessionsCreate(ctx, req)
	case "sessions.list":
		return s.cmdSessionsList(), nil
	case "sessions.destroy":
		return s.cmdSessionsDestroy(req)
	case "request.get":
		return s.cmdRequest(ctx, req, "GET")
	case "request.post":
		return s.cmdRequest(ctx, req, "POST")
	case cmdSolveTurnstile:
		return s.cmdRequest(ctx, req, "GET")
	default:
		return V1Response{}, fmt.Errorf("Request parameter 'cmd' = '%s' is invalid.", req.Cmd)
	}
}

func (s *Service) cmdSessionsCreate(ctx context.Context, req *V1Request) (V1Response, error) {
	cfg := s.currentConfig()
	proxy := req.Proxy
	if proxy == nil {
		proxy = cfg.DefaultProxy
	}
	item, fresh, err := s.sessions.create(ctx, req.Session, proxy, false)
	if err != nil {
		return V1Response{}, err
	}
	if !fresh {
		return V1Response{
			Status:  StatusOK,
			Message: "Session already exists.",
			Session: item.id,
		}, nil
	}
	s.storeUserAgentFromBrowser(ctx, item.browser)
	return V1Response{
		Status:  StatusOK,
		Message: "Session created successfully.",
		Session: item.id,
	}, nil
}

func (s *Service) cmdSessionsList() V1Response {
	ids := s.sessions.ids()
	return V1Response{
		Status:   StatusOK,
		Message:  "",
		Sessions: &ids,
	}
}

func (s *Service) cmdSessionsDestroy(req *V1Request) (V1Response, error) {
	if !s.sessions.destroy(req.Session) {
		return V1Response{}, errSessionClosed
	}
	return V1Response{
		Status:  StatusOK,
		Message: "The session has been removed.",
	}, nil
}

func (s *Service) cmdRequest(ctx context.Context, req *V1Request, method string) (V1Response, error) {
	logger := s.currentLogger()
	if req.URL == "" {
		return V1Response{}, fmt.Errorf("Request parameter 'url' is mandatory in '%s' command.", req.Cmd)
	}
	// Restrict to http(s). The URL is handed to a real browser, so file://,
	// chrome:// and friends would let a caller read local files or internal
	// pages and get the rendered HTML back in the response.
	if parsed, err := neturl.Parse(req.URL); err != nil || parsed.Host == "" ||
		(!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
		return V1Response{}, errors.New("Request parameter 'url' must be an absolute http or https URL.")
	}
	if req.Cmd == cmdSolveTurnstile && strings.TrimSpace(req.Sitekey) == "" {
		return V1Response{}, fmt.Errorf("Request parameter 'sitekey' is mandatory in '%s' command.", req.Cmd)
	}
	if method == "GET" && req.PostData != "" {
		return V1Response{}, errors.New("Cannot use 'postBody' when sending a GET request.")
	}
	if method == "POST" && req.PostData == "" {
		return V1Response{}, errors.New("Request parameter 'postData' is mandatory in 'request.post' command.")
	}
	if req.Download != nil {
		logger.Warn("request parameter 'download' was removed in FlareSolverr v2")
	}
	if req.ReturnRawHTML != nil {
		logger.Warn("request parameter 'returnRawHtml' was removed in FlareSolverr v2")
	}

	result, message, err := s.resolveChallenge(ctx, req, method)
	if err != nil {
		return V1Response{}, err
	}
	return V1Response{
		Status:   StatusOK,
		Message:  message,
		Solution: result,
	}, nil
}

func (s *Service) resolveChallenge(ctx context.Context, req *V1Request, method string) (*ChallengeResolutionResult, string, error) {
	cfg := s.currentConfig()
	var (
		client browserClient
		item   *session
		err    error
	)
	proxy := req.Proxy
	if proxy == nil {
		proxy = cfg.DefaultProxy
	}
	cookies := req.Cookies

	if req.Session != "" {
		ttl := time.Duration(req.SessionTTLMinutes) * time.Minute
		item, _, err = s.sessions.get(ctx, req.Session, proxy, ttl)
		if err != nil {
			return nil, "", err
		}
		proxy = item.proxy
	} else {
		// A session has cookies of its own.
		if req.UseCache {
			if known := s.clearances.get(req.URL, proxy); known != nil {
				if wantsOnlyCookies(req) {
					return solutionFromCache(req, known), messageFromCache, nil
				}
				cookies = addMissingCookies(cookies, known)
			}
		}
		// Only a configured user agent may reach the launch arguments, never the
		// cached one: see the note in sessionStore.create.
		cfg := cfg.withDefaults()
		client, err = s.factory.New(ctx, cfg, proxy)
		if err != nil {
			return nil, "", fmt.Errorf("create ephemeral browser: %w", err)
		}
		defer client.Close()
	}

	request := browserRequest{
		URL:               req.URL,
		Method:            method,
		PostData:          req.PostData,
		Cookies:           cookies,
		MaxTimeoutMS:      req.MaxTimeout,
		ReturnOnlyCookies: req.ReturnOnlyCookies,
		ReturnScreenshot:  req.ReturnScreenshot,
		WaitInSeconds:     req.WaitInSeconds,
		DisableMedia:      req.DisableMedia != nil && *req.DisableMedia || req.DisableMedia == nil && cfg.DisableMedia,
		TabsTillVerify:    req.TabsTillVerify,
		LogHTML:           cfg.LogHTML,
	}
	if req.Cmd == cmdSolveTurnstile {
		request.Widget = &browserpkg.Widget{
			Sitekey: strings.TrimSpace(req.Sitekey),
			Action:  req.Action,
			CData:   req.CData,
		}
	}

	if item != nil {
		item.mu.Lock()
		defer item.mu.Unlock()
		// destroy/destroyAll (including the one ApplyConfig triggers on every
		// settings save) can have closed this session between the lookup above
		// and this lock. Report that as a missing session instead of driving a
		// dead browser and surfacing a transport error.
		if item.closed {
			return nil, "", errSessionClosed
		}
		client = item.browser
	}

	started := time.Now()
	res, err := client.Resolve(ctx, request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "", resolveTimeoutError(req.MaxTimeout, time.Since(started))
		}
		return nil, "", fmt.Errorf("Error solving the challenge. %s", stringsReplace(err.Error()))
	}
	if res != nil && res.Result != nil {
		s.storeUserAgent(res.Result.UserAgent)
		s.clearances.store(req.URL, proxy, res.Result)
	}
	return res.Result, res.Message, nil
}

const (
	cmdSolveTurnstile = "turnstile.solve"
	messageFromCache  = "Cookies from the cache."
)

// wantsOnlyCookies tells whether the cache can answer without a browser.
func wantsOnlyCookies(req *V1Request) bool {
	return req.Cmd == "request.get" && req.ReturnOnlyCookies && !req.ReturnScreenshot && req.TabsTillVerify == nil
}

func solutionFromCache(req *V1Request, known *clearance) *ChallengeResolutionResult {
	return &ChallengeResolutionResult{
		URL:       req.URL,
		Status:    200,
		UserAgent: known.userAgent,
		Cookies:   slices.Clone(known.cookies),
	}
}

// addMissingCookies leaves alone what the caller has set.
func addMissingCookies(own []Cookie, known *clearance) []Cookie {
	cookies := slices.Clone(own)
	for _, cookie := range known.cookies {
		if !slices.ContainsFunc(own, func(o Cookie) bool { return o.Name == cookie.Name }) {
			cookies = append(cookies, cookie)
		}
	}
	return cookies
}

// solveFor has a browser pass the challenge at url, for a request that does not
// come from one. stale is what the site no longer accepts.
func (s *Service) solveFor(ctx context.Context, url string, proxy *Proxy, stale *clearance) (*clearance, error) {
	end, err := s.clearances.turn(ctx, url, proxy)
	if err != nil {
		return nil, err
	}
	defer end()
	if known := s.clearances.get(url, proxy); known != nil && known != stale {
		return known, nil
	}

	if proxy == nil {
		// Saved settings may have brought another default since.
		proxy = &Proxy{}
	}
	visit := &V1Request{
		Cmd:               "request.get",
		URL:               url,
		Proxy:             proxy,
		MaxTimeout:        defaultMaxTimeoutMS,
		ReturnOnlyCookies: true,
	}
	if _, _, err := s.resolveChallenge(ctx, visit, "GET"); err != nil {
		return nil, err
	}
	if known := s.clearances.get(url, proxy); known != nil && known != stale {
		return known, nil
	}
	return nil, errors.New("The browser got in, but the site gave it no clearance cookie. Use request.get instead.")
}

// timeoutSlack absorbs the gap between a deadline firing inside the backend and
// the error arriving here: teardown, the last driver round-trip, scheduling.
const timeoutSlack = 2 * time.Second

// resolveTimeoutError names the deadline that actually fired.
//
// Every backend builds its own maxTimeout context inside Resolve, so the context
// this package holds never reports the budget running out — the budget and the
// WebDriver client's own 30-second per-command timeout both surface here as a
// bare context.DeadlineExceeded. Blaming maxTimeout for both is how a request
// that failed after 37 seconds came back saying "Timeout after 220 seconds",
// pointing whoever read it at a number that was never reached.
func resolveTimeoutError(maxTimeoutMS int, elapsed time.Duration) error {
	budget := time.Duration(maxTimeoutMS) * time.Millisecond
	if elapsed+timeoutSlack >= budget {
		// The wording FlareSolverr has always used here; clients match on it.
		return fmt.Errorf("Error solving the challenge. Timeout after %s seconds.", formatTimeoutSeconds(maxTimeoutMS))
	}
	return fmt.Errorf("Error solving the challenge. The browser stopped responding after %s seconds, well inside the %s-second maxTimeout.",
		formatElapsedSeconds(elapsed), formatTimeoutSeconds(maxTimeoutMS))
}

// formatElapsedSeconds renders a measured duration the way formatTimeoutSeconds
// renders a configured one.
func formatElapsedSeconds(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 1, 64)
}

func formatTimeoutSeconds(timeoutMS int) string {
	seconds := float64(timeoutMS)
	if seconds < 1 {
		seconds = 1
	}
	seconds /= 1000
	return strconv.FormatFloat(seconds, 'f', -1, 64)
}

func (s *Service) getUserAgent(ctx context.Context) string {
	_ = ctx
	return s.peekUserAgent()
}

func (s *Service) peekUserAgent() string {
	s.userAgentMu.Lock()
	defer s.userAgentMu.Unlock()
	return s.userAgent
}

func (s *Service) storeUserAgent(value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}

	s.userAgentMu.Lock()
	if s.userAgent == "" {
		s.userAgent = value
	}
	s.userAgentMu.Unlock()
}

func (s *Service) storeUserAgentFromBrowser(ctx context.Context, client browserClient) {
	if client == nil || s.peekUserAgent() != "" {
		return
	}

	userAgent, err := client.UserAgent(ctx)
	if err != nil {
		s.currentLogger().Debug("read browser user agent failed", "err", err)
		return
	}
	s.storeUserAgent(userAgent)
}

func (s *Service) currentConfig() Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

func (s *Service) currentLogger() Logger {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.logger
}

func stringsReplace(value string) string {
	return strings.NewReplacer("\n", "\\n", "\r", "").Replace(value)
}
