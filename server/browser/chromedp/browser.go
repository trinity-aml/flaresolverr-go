package chromedpbackend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
	"github.com/trinity-aml/flaresolverr-go/server/browser/cdpauth"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

type Config = browserpkg.Config
type Proxy = browserpkg.Proxy
type Cookie = browserpkg.Cookie
type ChallengeResolutionResult = browserpkg.ChallengeResolutionResult
type Logger = browserpkg.Logger
type Request = browserpkg.Request
type Result = browserpkg.Result
type Client = browserpkg.Client
type clickTarget = browserpkg.ClickTarget
type point = browserpkg.Point
type documentResponse = browserpkg.DocumentResponse

// These are the shared implementations from server/browser/common.go. This
// backend used to carry private copies of every one of them, which is how the
// double-encoding bug fixed in BuildPostFormHTML survived here long after it
// was fixed for the WebDriver backends. Keep aliasing — never re-declare.
var appendWithEnv = browserpkg.AppendWithEnv
var buildPostFormHTML = browserpkg.BuildPostFormHTML
var scrubUserAgent = browserpkg.ScrubUserAgent
var blockedURLs = browserpkg.BlockedURLs
var normalizeBlockedPattern = browserpkg.NormalizeBlockedPattern
var accessDeniedTitles = browserpkg.AccessDeniedTitles
var accessDeniedSelectors = browserpkg.AccessDeniedSelectors
var challengeTitles = browserpkg.ChallengeTitles
var challengeSelectors = browserpkg.ChallengeSelectors
var turnstileSelectors = browserpkg.TurnstileSelectors
var firstCookiePath = browserpkg.FirstCookiePath
var sleepContext = browserpkg.SleepContext
var tabbableTargets = browserpkg.TabbableTargets
var summarizeClickTarget = browserpkg.SummarizeClickTarget
var clickPointsForTarget = browserpkg.ClickPointsForTarget
var isVerifyButtonTarget = browserpkg.IsVerifyButtonTarget
var isChallengeIframeTarget = browserpkg.IsChallengeIframeTarget
var summarizeCandidateTargets = browserpkg.SummarizeCandidateTargets
var relevantChallengeTargets = browserpkg.RelevantChallengeTargets
var fallbackChallengeTargets = browserpkg.FallbackChallengeTargets
var challengeAutoWaitDuration = browserpkg.ChallengeAutoWaitDuration
var chromeArgValue = browserpkg.ChromeArgValue
var createTransientDir = browserpkg.CreateTransientDir
var firstNonEmpty = browserpkg.FirstNonEmpty

type chromedpBrowser struct {
	cfg    Config
	logger Logger
	proxy  *Proxy

	allocCtx    context.Context
	allocCancel context.CancelFunc
	browserCtx  context.Context
	browserStop context.CancelFunc

	xvfbProc        *browserpkg.XvfbProcess
	previousDisplay string
	userDataDir     string
	keepUserDataDir bool
	cachedUserAgent string
	responseMu      sync.Mutex
	documentResp    documentResponse

	mu sync.Mutex
}

func NewChromedp(ctx context.Context, cfg Config, proxy *Proxy) (Client, error) {
	b := &chromedpBrowser{
		cfg:             cfg,
		logger:          cfg.Logger,
		proxy:           proxy,
		previousDisplay: os.Getenv("DISPLAY"),
	}

	if err := b.prepareUserDataDir(); err != nil {
		return nil, err
	}

	opts, err := b.execAllocatorOptions(ctx)
	if err != nil {
		b.cleanupUserDataDir()
		b.stopDisplay()
		return nil, err
	}

	b.allocCtx, b.allocCancel = chromedp.NewExecAllocator(context.Background(), opts...)
	b.browserCtx, b.browserStop = chromedp.NewContext(b.allocCtx)
	b.trackDocumentResponses()

	if err := chromedp.Run(b.browserCtx); err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("start chrome: %w", err)
	}

	if err := b.installStealth(); err != nil {
		_ = b.Close()
		return nil, err
	}

	if err := b.enableProxyAuth(); err != nil {
		_ = b.Close()
		return nil, err
	}

	return b, nil
}

func (b *chromedpBrowser) execAllocatorOptions(ctx context.Context) ([]chromedp.ExecAllocatorOption, error) {
	env := b.cfg.Environ()
	effectiveHeadless, display, err := b.prepareHeadlessMode(ctx)
	if err != nil {
		return nil, err
	}
	if display != "" {
		env = appendWithEnv(env, "DISPLAY", display)
	}

	opts := []chromedp.ExecAllocatorOption{
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.WindowSize(1920, 1080),
		chromedp.Flag("disable-search-engine-choice-screen", true),
		chromedp.Flag("disable-setuid-sandbox", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		// Chrome's zygote is what *reaps* renderer processes when their page
		// goes away. With --no-zygote each renderer is forked straight off the
		// browser process and nothing retires it, so a long-lived session
		// accumulates one renderer per site instance for as long as it runs.
		//
		// Measured on the production box 2026-11-14 inside one 57-minute
		// browser session: **77 live `--type=renderer` processes at ~230 MB
		// each, zero `--type=zygote`**, every one of them parented directly to
		// the browser main process, a new one about every 23 seconds and not a
		// single exit. The service cgroup's anonymous memory went 589 MB →
		// 6723 MB in an hour (~77 MB/min) while the Go runtime's own `sys`
		// stayed flat at 1066–1195 MB — i.e. all of it was in child processes,
		// which is exactly the part a Go heap profile cannot see.
		//
		// The flag has been here since the initial commit (7c31df6), so it was
		// inherited with a copied flag set rather than chosen. Do not restore
		// it: it buys nothing here and it is the whole mechanism behind
		// jacred's long runs climbing to ~77% of the box's RAM.
		// A hard ceiling under the zygote fix, not instead of it. One
		// navigation to a Cloudflare page needs the main document's renderer
		// plus a separate one for the cross-origin challenges.cloudflare.com
		// iframe, and this session navigates one window at a time, so four is
		// comfortable slack. Reusing a renderer across sites weakens site
		// isolation, which is meaningless for an automation browser driving
		// one page at a time, and this is Chrome's own documented knob for
		// memory-constrained hosts.
		chromedp.Flag("renderer-process-limit", "4"),
		chromedp.Flag("ignore-certificate-errors", true),
		chromedp.Flag("ignore-ssl-errors", true),
		chromedp.Flag("remote-allow-origins", "*"),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		// Cloudflare renders the Turnstile widget inside a *closed* shadow
		// root, which querySelectorAll and el.shadowRoot cannot see. Stealth
		// Chromium builds expose it as el.fakeShadowRoot behind this flag;
		// stock Chrome ignores the unknown feature name.
		chromedp.Flag("enable-blink-features", "FakeShadowRoot"),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("start-maximized", true),
		// The window is placed off-screen below. Chrome counts such a window as
		// covered: its pages are hidden, draw nothing and never answer a mouse
		// event, so no click ever reached a checkbox. chromedriver adds this
		// flag by itself, which is why only this backend needs it here.
		chromedp.Flag("disable-backgrounding-occluded-windows", true),
		chromedp.Env(env...),
	}

	if b.cfg.BrowserPath != "" {
		opts = append(opts, chromedp.ExecPath(b.cfg.BrowserPath))
	}
	// Normalised, never the raw $LANG — see browser.AcceptLanguageFromLocale.
	if lang := b.cfg.LanguageTag(); lang != "" {
		opts = append(opts, chromedp.Flag("accept-lang", lang))
		opts = append(opts, chromedp.Flag("lang", lang))
	}
	if !effectiveHeadless && runtime.GOOS != "windows" {
		opts = append(opts, chromedp.Flag("window-position", "-2400,-2400"))
	}
	if effectiveHeadless {
		opts = append(opts, chromedp.Flag("headless", "new"))
	}
	if ua := strings.TrimSpace(b.cfg.StartupUserAgent); ua != "" {
		opts = append(opts, chromedp.Flag("user-agent", ua))
	}
	if b.userDataDir != "" {
		opts = append(opts, chromedp.Flag("user-data-dir", b.userDataDir))
	}
	if b.proxy != nil && b.proxy.URL != "" {
		opts = append(opts, chromedp.Flag("proxy-server", b.proxy.URL))
		opts = append(opts, chromedp.Flag(browserpkg.WebRTCPolicyFlag, browserpkg.WebRTCProxiedOnly))
	}
	opts = append(opts, parseChromeArgs(os.Getenv("CHROME_ARGS"))...)

	return opts, nil
}

func (b *chromedpBrowser) installStealth() error {
	const stealthScript = `(() => {
		const safeDefine = (obj, prop, getter) => {
			if (!obj) return;
			try {
				Object.defineProperty(obj, prop, { get: getter, configurable: true });
			} catch (_) {}
		};

		try {
			Object.defineProperty(window, 'navigator', {
				value: new Proxy(navigator, {
					has: (target, key) => (key === 'webdriver' ? false : key in target),
					get: (target, key) => {
						if (key === 'webdriver') return false;
						const value = target[key];
						return typeof value === 'function' ? value.bind(target) : value;
					},
				}),
				configurable: true,
			});
		} catch (_) {}

		safeDefine(navigator, 'maxTouchPoints', () => 1);
		if (navigator.connection) {
			safeDefine(navigator.connection, 'rtt', () => 100);
		}
		// Read before anything is defined, and defined only if the browser has
		// nothing to report. These getters used to read the very property they
		// define, so a page got a RangeError where a real browser has a list.
		const nativeLanguages = navigator.languages;
		if (!nativeLanguages || !nativeLanguages.length) {
			safeDefine(navigator, 'languages', () => ['en-US', 'en']);
		}
		const nativePlugins = navigator.plugins;
		if (!nativePlugins || !nativePlugins.length) {
			safeDefine(navigator, 'plugins', () => [1, 2, 3, 4, 5]);
		}

		window.chrome = window.chrome || {
			app: {
				isInstalled: false,
				InstallState: {
					DISABLED: 'disabled',
					INSTALLED: 'installed',
					NOT_INSTALLED: 'not_installed',
				},
				RunningState: {
					CANNOT_RUN: 'cannot_run',
					READY_TO_RUN: 'ready_to_run',
					RUNNING: 'running',
				},
			},
			runtime: {
				OnInstalledReason: {
					CHROME_UPDATE: 'chrome_update',
					INSTALL: 'install',
					SHARED_MODULE_UPDATE: 'shared_module_update',
					UPDATE: 'update',
				},
				OnRestartRequiredReason: {
					APP_UPDATE: 'app_update',
					OS_UPDATE: 'os_update',
					PERIODIC: 'periodic',
				},
				PlatformArch: {
					ARM: 'arm',
					ARM64: 'arm64',
					MIPS: 'mips',
					MIPS64: 'mips64',
					X86_32: 'x86-32',
					X86_64: 'x86-64',
				},
				PlatformNaclArch: {
					ARM: 'arm',
					MIPS: 'mips',
					MIPS64: 'mips64',
					X86_32: 'x86-32',
					X86_64: 'x86-64',
				},
				PlatformOs: {
					ANDROID: 'android',
					CROS: 'cros',
					LINUX: 'linux',
					MAC: 'mac',
					OPENBSD: 'openbsd',
					WIN: 'win',
				},
				RequestUpdateCheckStatus: {
					NO_UPDATE: 'no_update',
					THROTTLED: 'throttled',
					UPDATE_AVAILABLE: 'update_available',
				},
			},
		};
		window.chrome.app = window.chrome.app || { isInstalled: false };
		window.chrome.runtime = window.chrome.runtime || {};

		if (!window.Notification) {
			window.Notification = { permission: 'denied' };
		}

		if (navigator.permissions && navigator.permissions.query) {
			const originalQuery = navigator.permissions.query.bind(navigator.permissions);
			navigator.permissions.__proto__.query = (parameters) =>
				parameters && parameters.name === 'notifications'
					? Promise.resolve({ state: window.Notification.permission })
					: originalQuery(parameters);
		}

		const oldCall = Function.prototype.call;
		function patchedCall() {
			return oldCall.apply(this, arguments);
		}
		Function.prototype.call = patchedCall;

		const nativeToStringFunctionString = Error.toString().replace(/Error/g, 'toString');
		const oldToString = Function.prototype.toString;
		function functionToString() {
			if (this === navigator.permissions.query) {
				return 'function query() { [native code] }';
			}
			if (this === functionToString) {
				return nativeToStringFunctionString;
			}
			return oldCall.call(oldToString, this);
		}
		Function.prototype.toString = functionToString;

		const patchWebGL = (ctor) => {
			if (!ctor || !ctor.prototype || !ctor.prototype.getParameter) return;
			const original = ctor.prototype.getParameter;
			ctor.prototype.getParameter = function(parameter) {
				if (parameter === 37445) return 'Intel Inc.';
				if (parameter === 37446) return 'Intel Iris OpenGL Engine';
				return original.apply(this, arguments);
			};
		};

		patchWebGL(window.WebGLRenderingContext);
		patchWebGL(window.WebGL2RenderingContext);
	})();`

	return chromedp.Run(
		b.browserCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			_, err := page.AddScriptToEvaluateOnNewDocument(stealthScript).Do(ctx)
			return err
		}),
		chromedp.ActionFunc(func(ctx context.Context) error {
			var currentUA string
			if err := chromedp.Evaluate(`navigator.userAgent`, &currentUA).Do(ctx); err != nil {
				return err
			}

			overrideUA := strings.TrimSpace(b.cfg.StartupUserAgent)
			if overrideUA == "" {
				overrideUA = scrubUserAgent(currentUA)
			}
			if overrideUA == "" || overrideUA == currentUA {
				return nil
			}

			if err := emulation.SetFocusEmulationEnabled(true).Do(ctx); err != nil {
				b.logger.Debug("focus emulation setup failed", "err", err)
			}
			if err := emulation.SetUserAgentOverride(overrideUA).WithAcceptLanguage(firstNonEmpty(b.cfg.LanguageTag(), "en-US")).WithPlatform(runtime.GOOS).Do(ctx); err != nil {
				b.logger.Debug("user agent override failed", "err", err)
				return nil
			}
			return nil
		}),
	)
}

func (b *chromedpBrowser) prepareHeadlessMode(ctx context.Context) (bool, string, error) {
	if !b.cfg.Headless || runtime.GOOS == "windows" {
		return b.cfg.Headless, "", nil
	}

	if display := os.Getenv("DISPLAY"); display != "" {
		return false, display, nil
	}

	xvfbPath, err := exec.LookPath("Xvfb")
	if err != nil {
		b.logger.Warn("HEADLESS=true without DISPLAY or Xvfb; falling back to Chrome headless mode")
		return true, "", nil
	}

	display, err := b.startDisplay(ctx, xvfbPath)
	if err != nil {
		return false, "", err
	}
	return false, display, nil
}

func (b *chromedpBrowser) startDisplay(ctx context.Context, xvfbPath string) (string, error) {
	proc, display, err := browserpkg.StartXvfb(ctx, xvfbPath)
	if err != nil {
		return "", err
	}
	b.xvfbProc = proc
	return display, nil
}

func (b *chromedpBrowser) enableProxyAuth() error {
	if b.proxy == nil || b.proxy.Username == "" {
		return nil
	}
	// Shared with the chromedriver backend, which reaches a browser it does not
	// own through cdpauth.AttachRemote. This handler used to live here as a
	// private copy — the kind that drifts.
	return cdpauth.Install(b.browserCtx, b.proxy.Username, b.proxy.Password, b.logger)
}

func (b *chromedpBrowser) trackDocumentResponses() {
	chromedp.ListenTarget(b.browserCtx, func(ev any) {
		event, ok := ev.(*network.EventResponseReceived)
		if !ok || event == nil || event.Type != network.ResourceTypeDocument || event.Response == nil {
			return
		}

		b.responseMu.Lock()
		b.documentResp = documentResponse{
			URL:     event.Response.URL,
			Status:  int(event.Response.Status),
			Headers: browserpkg.NormalizeResponseHeaders(event.Response.Headers),
		}
		b.responseMu.Unlock()
	})
}

func (b *chromedpBrowser) resetDocumentResponse() {
	b.responseMu.Lock()
	b.documentResp = documentResponse{}
	b.responseMu.Unlock()
}

func (b *chromedpBrowser) documentResponse(currentURL string) documentResponse {
	b.responseMu.Lock()
	defer b.responseMu.Unlock()

	if b.documentResp.Status == 0 && len(b.documentResp.Headers) == 0 {
		return documentResponse{}
	}
	if currentURL == "" || b.documentResp.URL == "" || browserpkg.URLsEquivalent(currentURL, b.documentResp.URL) {
		return b.documentResp
	}
	return documentResponse{}
}

func (b *chromedpBrowser) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	// chromedp.Cancel, unlike the bare cancel funcs, waits for the browser
	// process to actually exit. Cancelling and deleting straight away races a
	// still-running Chrome, which then recreates its profile files after the
	// RemoveAll below — leaking one scratch dir per request.
	if b.browserCtx != nil {
		if err := chromedp.Cancel(b.browserCtx); err != nil {
			b.logger.Debug("wait for chrome to exit failed", "err", err)
		}
		b.browserCtx = nil
	}
	if b.browserStop != nil {
		b.browserStop()
		b.browserStop = nil
	}
	if b.allocCancel != nil {
		b.allocCancel()
		b.allocCancel = nil
	}
	b.cleanupUserDataDir()
	b.stopDisplay()
	return nil
}

func (b *chromedpBrowser) stopDisplay() {
	if b.xvfbProc != nil {
		_ = b.xvfbProc.Stop()
		b.xvfbProc = nil
	}
	if b.previousDisplay == "" {
		_ = os.Unsetenv("DISPLAY")
	} else {
		_ = os.Setenv("DISPLAY", b.previousDisplay)
	}
}

func (b *chromedpBrowser) prepareUserDataDir() error {
	customDir := chromeArgValue(os.Getenv("CHROME_ARGS"), "user-data-dir")
	if customDir != "" {
		b.userDataDir = customDir
		b.keepUserDataDir = true
		return nil
	}

	dir, err := createTransientDir("flaresolverr-go-profile-*")
	if err != nil {
		return fmt.Errorf("create browser profile dir: %w", err)
	}
	b.userDataDir = dir
	b.keepUserDataDir = false
	return nil
}

func (b *chromedpBrowser) cleanupUserDataDir() {
	if b.keepUserDataDir || strings.TrimSpace(b.userDataDir) == "" {
		return
	}
	_ = os.RemoveAll(b.userDataDir)
	b.userDataDir = ""
}

func (b *chromedpBrowser) UserAgent(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	runCtx, cancel := b.newRunContext(ctx, 15*time.Second)
	defer cancel()

	return b.userAgent(runCtx)
}

func (b *chromedpBrowser) userAgent(ctx context.Context) (string, error) {
	if strings.TrimSpace(b.cachedUserAgent) != "" {
		return b.cachedUserAgent, nil
	}

	var ua string
	if err := chromedp.Run(ctx, chromedp.Evaluate(`navigator.userAgent`, &ua)); err != nil {
		return "", err
	}
	b.cachedUserAgent = scrubUserAgent(ua)
	return b.cachedUserAgent, nil
}

func (b *chromedpBrowser) Resolve(ctx context.Context, req Request) (*Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	timeout := time.Duration(max(req.MaxTimeoutMS, 1)) * time.Millisecond
	runCtx, cancel := b.newRunContext(ctx, timeout)
	defer cancel()

	result, message, err := b.resolve(runCtx, req)
	if err != nil {
		return nil, err
	}
	return &Result{Result: result, Message: message}, nil
}

func (b *chromedpBrowser) newRunContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	runCtx, runCancel := context.WithCancel(b.browserCtx)
	stopForward := make(chan struct{})
	if parent != nil {
		go func() {
			select {
			case <-parent.Done():
				runCancel()
			case <-stopForward:
			}
		}()
	}
	if timeout > 0 {
		timeoutCtx, timeoutCancel := context.WithTimeout(runCtx, timeout)
		return timeoutCtx, func() {
			close(stopForward)
			timeoutCancel()
			runCancel()
		}
	}
	return runCtx, func() {
		close(stopForward)
		runCancel()
	}
}

func (b *chromedpBrowser) resolve(ctx context.Context, req Request) (*ChallengeResolutionResult, string, error) {
	// Backend-specific: the CDP listener accumulates the main-document response
	// per navigation, so it has to be cleared before each request.
	b.resetDocumentResponse()
	return browserpkg.ResolvePage(ctx, b, req)
}

// ---------- browser.Page ----------

func (b *chromedpBrowser) SetMediaBlocked(ctx context.Context, blocked bool) error {
	patterns := make([]*network.BlockPattern, 0, len(blockedURLs))
	if blocked {
		for _, pattern := range blockedURLs {
			patterns = append(patterns, &network.BlockPattern{
				URLPattern: normalizeBlockedPattern(pattern),
				Block:      true,
			})
		}
	}
	return chromedp.Run(ctx,
		network.Enable(),
		network.SetBlockedURLs().WithURLPatterns(patterns),
	)
}

func (b *chromedpBrowser) Navigate(ctx context.Context, req Request) error {
	return b.navigate(ctx, req)
}

func (b *chromedpBrowser) SetPageCookies(ctx context.Context, rawURL string, cookies []Cookie) error {
	return b.setCookies(ctx, rawURL, cookies)
}

func (b *chromedpBrowser) Title(ctx context.Context) (string, error) { return b.pageTitle(ctx) }

func (b *chromedpBrowser) SelectorExists(ctx context.Context, selector string) (bool, error) {
	return b.selectorExists(ctx, selector)
}

func (b *chromedpBrowser) HTML(ctx context.Context) (string, error) { return b.pageHTML(ctx) }

func (b *chromedpBrowser) CurrentURL(ctx context.Context) (string, error) {
	return b.currentURL(ctx)
}

func (b *chromedpBrowser) PageUserAgent(ctx context.Context) (string, error) {
	return b.userAgent(ctx)
}

func (b *chromedpBrowser) PageCookies(ctx context.Context, currentURL string) ([]Cookie, error) {
	return b.currentCookies(ctx, currentURL)
}

func (b *chromedpBrowser) Screenshot(ctx context.Context) (string, error) {
	var screenshot []byte
	if err := chromedp.Run(ctx, chromedp.CaptureScreenshot(&screenshot)); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(screenshot), nil
}

func (b *chromedpBrowser) ChallengePresent(ctx context.Context) (bool, error) {
	return b.challengePresent(ctx)
}

func (b *chromedpBrowser) SolveChallenge(ctx context.Context, watch *browserpkg.ClearanceWatch) error {
	return b.solveChallenge(ctx, watch)
}

func (b *chromedpBrowser) DocumentReady(ctx context.Context) (bool, error) {
	var ready bool
	if err := chromedp.Run(ctx, chromedp.Evaluate(browserpkg.DocumentReadyScript, &ready)); err != nil {
		return false, err
	}
	return ready, nil
}

func (b *chromedpBrowser) DocumentResponse(_ context.Context, currentURL string) (documentResponse, error) {
	return b.documentResponse(currentURL), nil
}

func (b *chromedpBrowser) ApplyTurnstileToken(ctx context.Context, req Request, result *ChallengeResolutionResult) error {
	if req.TabsTillVerify == nil {
		return nil
	}
	token, err := b.resolveTurnstileToken(ctx, max(*req.TabsTillVerify, 1))
	if err != nil {
		return err
	}
	result.TurnstileToken = token
	return nil
}

func (b *chromedpBrowser) Evaluate(ctx context.Context, expression string, out any) error {
	var raw []byte
	if err := chromedp.Run(ctx, chromedp.Evaluate(expression, &raw)); err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (b *chromedpBrowser) ClickWidget(ctx context.Context) error {
	// This backend has no driver to tick the checkbox itself.
	for _, p := range []point{{X: 120, Y: 180}, {X: 400, Y: 300}, {X: 620, Y: 280}, {X: 340, Y: 260}, {X: 200, Y: 320}} {
		if err := chromedp.Run(ctx, chromedp.MouseEvent(input.MouseMoved, p.X, p.Y), chromedp.Sleep(40*time.Millisecond)); err != nil {
			return err
		}
	}
	frame, ok := b.challengeFrameTarget(ctx)
	if !ok {
		return nil
	}
	targets := []clickTarget{frame}
	var mirrored bool
	if err := b.Evaluate(ctx, browserpkg.RightToLeftScript, &mirrored); err == nil && mirrored {
		browserpkg.MarkMirrored(targets)
	}
	return b.clickAt(ctx, clickPointsForTarget(targets[0])[0])
}

func (b *chromedpBrowser) PageLogger() Logger      { return b.logger }
func (b *chromedpBrowser) LogHTMLConfigured() bool { return b.cfg.LogHTML }

func (b *chromedpBrowser) navigate(ctx context.Context, req Request) error {
	if strings.EqualFold(req.Method, "POST") {
		htmlDoc := buildPostFormHTML(req.URL, req.PostData)
		return chromedp.Run(ctx, chromedp.Navigate("data:text/html;charset=utf-8,"+url.PathEscape(htmlDoc)))
	}
	return chromedp.Run(ctx, chromedp.Navigate(req.URL))
}

func (b *chromedpBrowser) setCookies(ctx context.Context, rawURL string, cookies []Cookie) error {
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
		action := network.SetCookie(cookie.Name, cookie.Value).
			WithPath(firstCookiePath(cookie.Path)).
			WithSecure(cookie.Secure || secure).
			WithHTTPOnly(cookie.HTTPOnly)
		if cookie.Domain != "" {
			action = action.WithDomain(cookie.Domain)
		} else if domain != "" {
			action = action.WithDomain(domain)
		}
		if err := chromedp.Run(ctx, chromedp.ActionFunc(func(inner context.Context) error {
			return action.WithURL(rawURL).Do(inner)
		})); err != nil {
			return err
		}
	}

	return nil
}

func (b *chromedpBrowser) solveChallenge(ctx context.Context, watch *browserpkg.ClearanceWatch) error {
	b.debugChallengeState(ctx, "challenge-detected")

	attempt := 0
	for {
		found, err := b.challengePresent(ctx)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		if watch.Settled(ctx) {
			return browserpkg.ErrNoPageAfterChallenge
		}

		attempt++
		targets, err := b.clickTargets(ctx)
		if err != nil {
			b.logger.Debug("challenge target collection failed", "attempt", attempt, "err", err)
			targets = nil
		}
		relevant := relevantChallengeTargets(targets)
		waitFor := challengeAutoWaitDuration(relevant)

		cleared, err := b.waitChallengeGone(ctx, waitFor)
		if err != nil {
			return err
		}
		if cleared {
			return nil
		}

		if len(relevant) == 0 {
			b.logger.Debug("challenge still present without verify targets; falling back to keyboard verify", "attempt", attempt, "wait", waitFor.String(), "controls", summarizeCandidateTargets(targets))
		} else {
			b.logger.Debug("timeout waiting for challenge to clear", "attempt", attempt, "targets", summarizeCandidateTargets(relevant))
		}
		_ = b.clickVerify(ctx, 1)
	}
}

func (b *chromedpBrowser) resolveTurnstileToken(ctx context.Context, tabs int) (string, error) {
	for _, selector := range turnstileSelectors {
		exists, err := b.selectorExists(ctx, selector)
		if err != nil {
			return "", err
		}
		if !exists {
			continue
		}

		for {
			token, err := b.readInputValue(ctx, selector)
			if err != nil {
				return "", err
			}
			if token != "" {
				return token, nil
			}
			if err := b.clickVerify(ctx, tabs); err != nil {
				return "", err
			}
			if err := b.focusHelperButton(ctx); err != nil {
				return "", err
			}
			if err := sleepContext(ctx, time.Second); err != nil {
				return "", err
			}
		}
	}
	return "", nil
}

func (b *chromedpBrowser) clickVerify(ctx context.Context, tabs int) error {
	b.debugChallengeState(ctx, "before-click-verify")

	// Most specific first, stopping the moment the challenge clears. The iframe
	// step used to be last, which was harmless only while the widget could never
	// be found: clickTabbableChallengeTarget takes the first tabbable element on
	// the page, and on a bare interstitial that is the "Cloudflare" footer link.
	// Same ordering as the webdriver backend — keep them in step.
	steps := []struct {
		name string
		wait time.Duration
		run  func(context.Context) (bool, error)
	}{
		{"challenge iframe", 3 * time.Second, b.clickChallengeIframes},
		{"verify buttons", 2 * time.Second, b.clickVerifyButtons},
		{"tabbable target", 2 * time.Second, func(ctx context.Context) (bool, error) {
			return b.clickTabbableChallengeTarget(ctx, tabs)
		}},
	}

	for _, step := range steps {
		clicked, err := step.run(ctx)
		if err != nil {
			b.logger.Debug("challenge click step failed", "step", step.name, "err", err)
		}
		if !clicked {
			continue
		}
		if cleared, err := b.waitChallengeClear(ctx, step.wait); err == nil && cleared {
			b.logger.Debug("challenge cleared", "step", step.name)
			b.debugChallengeState(ctx, "after-click-verify")
			return nil
		}
	}

	// Key sequence last: Tab-then-Space aims at whatever happens to be focusable
	// rather than at the widget.
	if err := b.runWebDriverKeySequence(ctx, tabs); err != nil {
		b.logger.Debug("cloudflare verify key sequence failed", "err", err)
	}
	if cleared, err := b.waitChallengeClear(ctx, 1500*time.Millisecond); err == nil && cleared {
		return nil
	}

	b.debugChallengeState(ctx, "after-click-verify")
	return sleepContext(ctx, 2*time.Second)
}

func (b *chromedpBrowser) focusHelperButton(ctx context.Context) error {
	return chromedp.Run(ctx, chromedp.Evaluate(browserpkg.FocusHelperScript, nil))
}

func (b *chromedpBrowser) runWebDriverKeySequence(ctx context.Context, tabs int) error {
	if err := b.prepareWebDriverInput(ctx); err != nil {
		return err
	}
	if err := sleepContext(ctx, 5*time.Second); err != nil {
		return err
	}
	for i := 0; i < max(tabs, 1); i++ {
		if err := b.dispatchKeyStroke(ctx, kb.Tab); err != nil {
			return err
		}
		if err := sleepContext(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	if err := sleepContext(ctx, time.Second); err != nil {
		return err
	}
	return b.dispatchKeyStroke(ctx, " ")
}

func (b *chromedpBrowser) prepareWebDriverInput(ctx context.Context) error {
	if err := chromedp.Run(ctx,
		chromedp.ActionFunc(func(inner context.Context) error { return page.BringToFront().Do(inner) }),
		chromedp.ActionFunc(func(inner context.Context) error { return emulation.SetFocusEmulationEnabled(true).Do(inner) }),
		chromedp.Evaluate(`(() => {
			try { window.focus(); } catch (_) {}
			try {
				if (document.body && typeof document.body.focus === 'function') {
					document.body.focus();
				}
			} catch (_) {}
			return document.hasFocus ? document.hasFocus() : true;
		})()`, nil),
	); err != nil {
		return err
	}

	return b.clickAt(ctx, point{X: 12, Y: 12})
}

func (b *chromedpBrowser) dispatchKeyStroke(ctx context.Context, keys string) error {
	for _, r := range keys {
		for _, event := range kb.Encode(r) {
			if err := event.Do(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *chromedpBrowser) clickTabbableChallengeTarget(ctx context.Context, tabs int) (bool, error) {
	targets, err := b.clickTargets(ctx)
	if err != nil {
		return false, err
	}

	tabbables := tabbableTargets(targets)
	if len(tabbables) == 0 {
		return false, nil
	}

	index := max(tabs, 1) - 1
	if index >= len(tabbables) {
		index = len(tabbables) - 1
	}
	target := tabbables[index]

	b.logger.Debug("webdriver tabbable fallback target", "target", summarizeClickTarget(target))

	if err := b.focusTarget(ctx, target); err != nil {
		b.logger.Debug("focus target failed", "target", summarizeClickTarget(target), "err", err)
	}

	switch {
	case target.Kind == "iframe":
		for _, candidate := range clickPointsForTarget(target) {
			if err := b.clickAt(ctx, candidate); err == nil {
				return true, nil
			}
		}
	case target.Visible && target.Width > 0 && target.Height > 0:
		for _, candidate := range clickPointsForTarget(target) {
			if err := b.clickAt(ctx, candidate); err == nil {
				return true, nil
			}
		}
	}

	if err := b.dispatchKeyStroke(ctx, " "); err != nil {
		return false, err
	}
	return true, nil
}

func (b *chromedpBrowser) focusTarget(ctx context.Context, target clickTarget) error {
	script := browserpkg.FocusTargetScript(target)

	return chromedp.Run(ctx, chromedp.Evaluate(script, nil))
}

func (b *chromedpBrowser) clickVerifyButtons(ctx context.Context) (bool, error) {
	targets, err := b.clickTargets(ctx)
	if err != nil {
		return false, err
	}

	clicked := false
	for _, target := range targets {
		if !isVerifyButtonTarget(target) {
			continue
		}
		for _, candidate := range clickPointsForTarget(target) {
			if err := b.clickAt(ctx, candidate); err != nil {
				b.logger.Debug("verify button click attempt failed", "target", summarizeClickTarget(target), "err", err)
				continue
			}
			clicked = true
		}
	}
	return clicked, nil
}

func (b *chromedpBrowser) clickChallengeIframes(ctx context.Context) (bool, error) {
	targets, err := b.clickTargets(ctx)
	if err != nil {
		return false, err
	}

	clicked := false
	for _, target := range targets {
		if !isChallengeIframeTarget(target) {
			continue
		}
		for _, candidate := range clickPointsForTarget(target) {
			if err := b.clickAt(ctx, candidate); err != nil {
				b.logger.Debug("iframe click attempt failed", "target", summarizeClickTarget(target), "err", err)
				continue
			}
			clicked = true
			cleared, err := b.waitChallengeClear(ctx, 1500*time.Millisecond)
			if err == nil && cleared {
				return true, nil
			}
		}
	}
	return clicked, nil
}

func (b *chromedpBrowser) clickAt(ctx context.Context, p point) error {
	return chromedp.Run(
		ctx,
		chromedp.MouseEvent(input.MouseMoved, p.X, p.Y),
		chromedp.Sleep(150*time.Millisecond),
		chromedp.MouseClickXY(p.X, p.Y),
	)
}

func (b *chromedpBrowser) waitChallengeClear(ctx context.Context, d time.Duration) (bool, error) {
	if err := sleepContext(ctx, d); err != nil {
		return false, err
	}
	found, err := b.challengePresent(ctx)
	if err != nil {
		return false, err
	}
	return !found, nil
}

func (b *chromedpBrowser) waitChallengeGone(ctx context.Context, d time.Duration) (bool, error) {
	deadline := time.Now().Add(d)
	for {
		found, err := b.challengePresent(ctx)
		if err != nil {
			return false, err
		}
		if !found {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		if err := sleepContext(ctx, 100*time.Millisecond); err != nil {
			return false, err
		}
	}
}

// challengeFrameHost is the origin Cloudflare serves the Turnstile widget from.
const challengeFrameHost = "challenges.cloudflare.com"

func (b *chromedpBrowser) clickTargets(ctx context.Context) ([]clickTarget, error) {
	var targets []clickTarget
	const script = browserpkg.ClickTargetsScript

	if err := chromedp.Run(ctx, chromedp.Evaluate(script, &targets)); err != nil {
		return nil, err
	}

	// The page-side walk cannot see a Turnstile widget: Cloudflare hides it in a
	// *closed* shadow root, and --enable-blink-features=FakeShadowRoot no longer
	// exposes one (see w3c.ShadowRoot). The driver-based backends ask the driver;
	// this one has no driver, so it asks CDP, which pierces closed roots.
	//
	// Gated on a challenge being on screen: piercing returns the whole document,
	// and doing that on a real page is pure waste.
	if !slices.ContainsFunc(targets, browserpkg.IsChallengeIframeTarget) {
		if present, err := b.challengePresent(ctx); err == nil && present {
			if frame, ok := b.challengeFrameTarget(ctx); ok {
				targets = append(targets, frame)
			}
		}
	}
	if slices.ContainsFunc(targets, browserpkg.IsChallengeIframeTarget) {
		var mirrored bool
		if err := chromedp.Run(ctx, chromedp.Evaluate(browserpkg.RightToLeftScript, &mirrored)); err == nil && mirrored {
			browserpkg.MarkMirrored(targets)
		}
	}
	return targets, nil
}

// challengeFrameTarget finds the Turnstile iframe through CDP and describes it
// the way the page-side walker would have.
//
// Every failure is silent and reported as "not found": this runs on pages that
// legitimately carry no widget, and a passive challenge must stay a passive
// challenge rather than becoming an error.
func (b *chromedpBrowser) challengeFrameTarget(ctx context.Context) (clickTarget, bool) {
	var target clickTarget
	found := false

	err := chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		// pierce is the whole point: without it the closed shadow root hosting
		// the widget is simply absent from the returned tree.
		root, err := dom.GetDocument().WithDepth(-1).WithPierce(true).Do(ctx)
		if err != nil {
			return err
		}
		node := findChallengeFrameNode(root)
		if node == nil {
			return nil
		}

		box, err := dom.GetBoxModel().WithNodeID(node.NodeID).Do(ctx)
		if err != nil || box == nil || len(box.Border) < 8 {
			return err
		}
		// Border quad is x1,y1 … x4,y4 clockwise from the top-left.
		left, top := box.Border[0], box.Border[1]
		width, height := box.Border[2]-left, box.Border[5]-top
		if width <= 0 || height <= 0 {
			return nil
		}

		target = clickTarget{
			Kind:    "iframe",
			Tag:     "iframe",
			ID:      nodeAttribute(node, "id"),
			Title:   nodeAttribute(node, "title"),
			Src:     nodeAttribute(node, "src"),
			Left:    left,
			Top:     top,
			Width:   width,
			Height:  height,
			Visible: true,
		}
		found = true
		return nil
	}))
	if err != nil {
		b.logger.Debug("cdp lookup for the challenge frame failed", "err", err)
		return clickTarget{}, false
	}
	if found {
		b.logger.Debug("challenge frame found through a closed shadow root",
			"id", target.ID, "rect", fmt.Sprintf("(%.0f,%.0f %.0fx%.0f)",
				target.Left, target.Top, target.Width, target.Height))
	}
	return target, found
}

// findChallengeFrameNode walks a pierced DOM tree for the challenge iframe.
// Shadow roots and iframe content documents hang off their own fields rather
// than off Children, so all three have to be followed.
func findChallengeFrameNode(node *cdp.Node) *cdp.Node {
	if node == nil {
		return nil
	}
	if strings.EqualFold(node.NodeName, "iframe") &&
		strings.Contains(nodeAttribute(node, "src"), challengeFrameHost) {
		return node
	}
	for _, child := range node.Children {
		if found := findChallengeFrameNode(child); found != nil {
			return found
		}
	}
	for _, shadow := range node.ShadowRoots {
		if found := findChallengeFrameNode(shadow); found != nil {
			return found
		}
	}
	if found := findChallengeFrameNode(node.ContentDocument); found != nil {
		return found
	}
	return nil
}

func nodeAttribute(node *cdp.Node, name string) string {
	for i := 0; i+1 < len(node.Attributes); i += 2 {
		if node.Attributes[i] == name {
			return node.Attributes[i+1]
		}
	}
	return ""
}

func (b *chromedpBrowser) debugChallengeState(ctx context.Context, stage string) {
	var activeElement string
	var hasFocus bool
	_ = chromedp.Run(ctx, chromedp.Evaluate(browserpkg.ActiveElementScript, &activeElement))
	_ = chromedp.Run(ctx, chromedp.Evaluate(browserpkg.HasFocusScript, &hasFocus))

	targets, err := b.clickTargets(ctx)
	if err != nil {
		b.logger.Debug("challenge state", "stage", stage, "activeElement", activeElement, "hasFocus", hasFocus, "targetsErr", err)
		return
	}

	relevant := summarizeCandidateTargets(relevantChallengeTargets(targets))
	fallback := summarizeCandidateTargets(fallbackChallengeTargets(targets))
	tabs := summarizeCandidateTargets(tabbableTargets(targets))

	b.logger.Debug("challenge state", "stage", stage, "activeElement", activeElement, "hasFocus", hasFocus, "targets", relevant, "controls", fallback, "tabStops", tabs)
}

func (b *chromedpBrowser) challengePresent(ctx context.Context) (bool, error) {
	// The challenge runtime is the authority here; the title and the selectors
	// below are fallbacks. See ChallengeTitles for why a title cannot carry
	// this: Cloudflare serves the interstitial in the browser's own language.
	var marked bool
	if err := chromedp.Run(ctx, chromedp.Evaluate(browserpkg.ChallengeMarkerScript, &marked)); err == nil {
		if marked {
			return true, nil
		}
	} else {
		b.logger.Debug("challenge marker probe failed", "err", err)
	}

	title, err := b.pageTitle(ctx)
	if err != nil {
		return false, err
	}
	for _, challengeTitle := range challengeTitles {
		if strings.EqualFold(title, challengeTitle) {
			return true, nil
		}
	}
	for _, selector := range challengeSelectors {
		exists, err := b.selectorExists(ctx, selector)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

func (b *chromedpBrowser) pageTitle(ctx context.Context) (string, error) {
	var title string
	err := chromedp.Run(ctx, chromedp.Title(&title))
	return title, err
}

func (b *chromedpBrowser) currentURL(ctx context.Context) (string, error) {
	var current string
	err := chromedp.Run(ctx, chromedp.Evaluate(`window.location.href`, &current))
	return current, err
}

func (b *chromedpBrowser) pageHTML(ctx context.Context) (string, error) {
	var htmlDoc string
	err := chromedp.Run(ctx, chromedp.OuterHTML("html", &htmlDoc, chromedp.ByQuery))
	return htmlDoc, err
}

func (b *chromedpBrowser) selectorExists(ctx context.Context, selector string) (bool, error) {
	var exists bool
	js := fmt.Sprintf(`document.querySelector(%q) !== null`, selector)
	err := chromedp.Run(ctx, chromedp.Evaluate(js, &exists))
	return exists, err
}

func (b *chromedpBrowser) readInputValue(ctx context.Context, selector string) (string, error) {
	var value string
	js := fmt.Sprintf(`(() => {
		const el = document.querySelector(%q);
		return el ? (el.value || '') : '';
	})()`, selector)
	err := chromedp.Run(ctx, chromedp.Evaluate(js, &value))
	return value, err
}

func (b *chromedpBrowser) currentCookies(ctx context.Context, currentURL string) ([]Cookie, error) {
	var entries []*network.Cookie
	err := chromedp.Run(ctx, chromedp.ActionFunc(func(inner context.Context) error {
		var innerErr error
		entries, innerErr = network.GetCookies().WithURLs([]string{currentURL}).Do(inner)
		return innerErr
	}))
	if err != nil {
		return nil, err
	}

	result := make([]Cookie, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		result = append(result, Cookie{
			Name:     entry.Name,
			Value:    entry.Value,
			Domain:   entry.Domain,
			Path:     entry.Path,
			HTTPOnly: entry.HTTPOnly,
			Secure:   entry.Secure,
			SameSite: string(entry.SameSite),
		})
	}
	return result, nil
}

func parseChromeArgs(raw string) []chromedp.ExecAllocatorOption {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	fields := strings.Fields(raw)
	opts := make([]chromedp.ExecAllocatorOption, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if !strings.HasPrefix(field, "--") {
			continue
		}
		field = strings.TrimPrefix(field, "--")
		if name, value, ok := strings.Cut(field, "="); ok {
			opts = append(opts, chromedp.Flag(name, value))
			continue
		}
		opts = append(opts, chromedp.Flag(field, true))
	}
	return opts
}
