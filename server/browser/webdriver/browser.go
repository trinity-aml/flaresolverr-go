package webdriverbackend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
	"github.com/trinity-aml/flaresolverr-go/server/browser/cdpauth"
	"github.com/trinity-aml/flaresolverr-go/server/browser/w3c"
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
var chromeArgValue = browserpkg.ChromeArgValue
var normalizeResponseHeaders = browserpkg.NormalizeResponseHeaders
var urlsEquivalent = browserpkg.URLsEquivalent
var createTransientDir = browserpkg.CreateTransientDir
var firstNonEmpty = browserpkg.FirstNonEmpty

const webdriverTabKey = "\uE004"

type webDriverBrowser struct {
	cfg    Config
	logger Logger
	proxy  *Proxy

	sess              *w3c.Session
	effectiveHeadless bool

	driver            *w3c.DriverProcess
	patchedDriverDir  string
	patchedDriverPath string
	driverRuntimeDir  string
	cachedUserAgent   string

	xvfbProc        *browserpkg.XvfbProcess
	previousDisplay string
	userDataDir     string
	keepUserDataDir bool
	perfLogPath     string

	// debuggerAddress is chromedriver's DevTools endpoint for this browser;
	// proxyAuthDetach closes the CDP connection opened onto it.
	debuggerAddress string
	proxyAuthDetach context.CancelFunc

	mu sync.Mutex
}

func NewWebDriver(ctx context.Context, cfg Config, proxy *Proxy) (Client, error) {
	b := &webDriverBrowser{
		cfg:             cfg,
		logger:          cfg.Logger,
		proxy:           proxy,
		previousDisplay: os.Getenv("DISPLAY"),
		sess: &w3c.Session{
			HTTP:      w3c.NewHTTPClient(),
			ErrPrefix: "webdriver",
		},
	}

	if err := b.prepareUserDataDir(); err != nil {
		return nil, err
	}
	if err := b.preparePatchedDriver(); err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.startDriver(ctx); err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.createSession(ctx); err != nil {
		_ = b.Close()
		return nil, err
	}
	// Before anything navigates: the first request through an authenticated
	// proxy is the one that gets the 407.
	if err := b.enableProxyAuth(); err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.installStealth(ctx); err != nil {
		_ = b.Close()
		return nil, err
	}

	return b, nil
}

func (b *webDriverBrowser) UserAgent(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	return b.userAgent(runCtx)
}

func (b *webDriverBrowser) Resolve(ctx context.Context, req Request) (*Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	timeout := time.Duration(max(req.MaxTimeoutMS, 1)) * time.Millisecond
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result, message, err := b.resolve(runCtx, req)
	// Sweep before returning, on the error path too: a failed solve is exactly
	// when a stray tab is most likely to have been left behind.
	b.sweepStrayWindows(ctx)
	if err != nil {
		return nil, err
	}
	return &Result{Result: result, Message: message}, nil
}

// sweepStrayWindows closes every tab except the one this session drives.
//
// **This is the renderer leak.** A `request.get` navigates a single window, so
// any other top-level context belongs to something the *page* opened, and
// nothing in this library ever closed them. A live tab means a live document,
// which means its renderer process cannot be retired — not by Chrome's zygote,
// not by `--renderer-process-limit` (strict site isolation gives a different
// site its own process whatever the limit says, which is why the cap read 4
// while the process count sat at 9).
//
// Measured on the production box 2026-11-14 through Chrome's own DevTools
// target list, 79 minutes into one session:
//
//	11 targets: 8 page, 1 iframe, 2 worker
//	7 of the 8 pages were https://www.cloudflare.com/?utm_source=challenge&…
//
// — the Cloudflare branding link from the challenge interstitial, opened in a
// new tab seven times and never closed, at ~230 MB of renderer each. The
// renderer count went 5 → 7 → 9 over 90 seconds while the cgroup's anonymous
// memory went 1207 → 1765 MB.
//
// **What opens it is not pinned down**, and the sweep is deliberately written
// not to care. The click path sends Tab then Space, and Space does not
// activate a link, so the obvious culprit does not explain it; the branding
// anchor is tabbable and `FallbackChallengeTargets` only ever selects
// iframes, buttons and inputs. Rather than guess at a preventer that might
// cover one variant, this closes whatever is there — which also covers the
// next thing a challenge page decides to open.
//
// Two WebDriver details are load-bearing. Closing the *current* window leaves
// the session with no current context, so the handle to keep is selected
// first and switched back to at the end. And a handle can vanish between the
// list and the switch, so every per-window error is logged and skipped rather
// than aborting the sweep — this runs on the way out of a request that has
// already produced its answer, and must never turn a good result into an
// error.
func (b *webDriverBrowser) sweepStrayWindows(ctx context.Context) {
	if b.sess == nil {
		return
	}
	// A short budget of its own: the request's context may already be done,
	// and this still has to run.
	sweepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	handles, err := b.sess.WindowHandles(sweepCtx)
	if err != nil || len(handles) <= 1 {
		return
	}
	keep, err := b.sess.WindowHandle(sweepCtx)
	if err != nil || keep == "" {
		keep = handles[0]
	}
	closed := 0
	for _, h := range handles {
		if h == keep {
			continue
		}
		if err := b.sess.SwitchToWindow(sweepCtx, h); err != nil {
			continue
		}
		if err := b.sess.CloseWindow(sweepCtx); err != nil {
			continue
		}
		closed++
	}
	// Whatever happened above, commands must land somewhere again.
	if err := b.sess.SwitchToWindow(sweepCtx, keep); err != nil {
		b.logger.Warn("could not switch back after sweeping stray windows", "err", err)
	}
	if closed > 0 {
		b.logger.Info("closed stray browser tabs the page opened", "closed", closed, "kept", 1)
	}
}

func (b *webDriverBrowser) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Bounded: this runs under b.mu, and destroyAll closes sessions serially, so
	// a wedged chromedriver would otherwise stall shutdown for the full 30s
	// httpClient timeout per session.
	deleteCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	b.sess.Delete(deleteCtx)
	cancel()
	b.driver.Stop()
	// Deleting the WebDriver session is the only thing that makes chromedriver
	// kill its Chrome, and the Delete above both has a 5 s budget and discards
	// its error — so a browser that stopped responding survives the driver and
	// is reparented to init, holding its renderers and its profile forever.
	// Measured on production 2026-11-15: three such orphans in fourteen hours,
	// 3918 MB of Chrome against 1395 MB once they were reaped, and only a
	// service restart ever cleared them. See browser.KillProcessesUsingUserDataDir.
	if !b.keepUserDataDir {
		if n := browserpkg.KillProcessesUsingUserDataDir(b.userDataDir); n > 0 {
			b.logger.Info("killed browser processes the driver left behind", "count", n, "dir", b.userDataDir)
		}
	}
	if b.patchedDriverDir != "" {
		_ = os.RemoveAll(b.patchedDriverDir)
		b.patchedDriverDir = ""
	}
	if b.driverRuntimeDir != "" {
		_ = os.RemoveAll(b.driverRuntimeDir)
		b.driverRuntimeDir = ""
	}
	if b.proxyAuthDetach != nil {
		// Plain cancels only — see cdpauth.AttachRemote. chromedp.Cancel here
		// would send Browser.close and take chromedriver's browser with it.
		b.proxyAuthDetach()
		b.proxyAuthDetach = nil
	}
	b.cleanupUserDataDir()
	b.stopDisplay()
	return nil
}

func (b *webDriverBrowser) preparePatchedDriver() error {
	driverPath := b.cfg.DriverPath
	if strings.TrimSpace(driverPath) == "" {
		return fmt.Errorf("chromedriver executable not found")
	}

	patchedPath, tempDir, err := patchChromeDriverBinary(driverPath)
	if err != nil {
		return err
	}
	b.patchedDriverPath = patchedPath
	b.patchedDriverDir = tempDir
	return nil
}

func (b *webDriverBrowser) startDriver(ctx context.Context) error {
	port, err := w3c.FreeLocalPort()
	if err != nil {
		return fmt.Errorf("reserve chromedriver port: %w", err)
	}

	effectiveHeadless, display, err := b.prepareHeadlessMode(ctx)
	if err != nil {
		return err
	}
	b.effectiveHeadless = effectiveHeadless

	env := b.cfg.Environ()
	if display != "" {
		env = appendWithEnv(env, "DISPLAY", display)
	}

	spec := w3c.DriverSpec{
		Name: "chromedriver",
		Path: b.patchedDriverPath,
		Args: []string{
			fmt.Sprintf("--port=%d", port),
			"--allowed-origins=*",
		},
		Env: env,
	}
	if b.cfg.DebugLogging {
		if err := b.prepareDriverRuntimeDir(); err != nil {
			return err
		}
		// chromedriver writes the log itself, so no output redirection.
		spec.LogPath = filepath.Join(b.driverRuntimeDir, "chromedriver.log")
		spec.Args = append(spec.Args, "--verbose", "--log-path="+spec.LogPath)
	}

	b.sess.BaseURL = fmt.Sprintf("http://127.0.0.1:%d", port)

	driver, err := w3c.StartDriver(ctx, spec, b.sess)
	if err != nil {
		return err
	}
	b.driver = driver
	return nil
}

func (b *webDriverBrowser) prepareDriverRuntimeDir() error {
	if b.driverRuntimeDir != "" {
		return nil
	}
	dir, err := createTransientDir("flaresolverr-go-webdriver-*")
	if err != nil {
		return fmt.Errorf("create chromedriver runtime dir: %w", err)
	}
	b.driverRuntimeDir = dir
	return nil
}

func (b *webDriverBrowser) createSession(ctx context.Context) error {
	args := b.chromeArgs()
	b.logger.Debug("creating webdriver session", "browser_path", b.cfg.BrowserPath, "headless", b.cfg.Headless, "effective_headless", b.effectiveHeadless, "display", os.Getenv("DISPLAY"), "args", args)

	chromeOptions := map[string]any{
		"args":                   args,
		"excludeSwitches":        []string{"enable-automation"},
		"useAutomationExtension": false,
	}
	if b.cfg.BrowserPath != "" {
		chromeOptions["binary"] = b.cfg.BrowserPath
	}

	payload := map[string]any{
		"capabilities": map[string]any{
			"alwaysMatch": map[string]any{
				"browserName":             "chrome",
				"acceptInsecureCerts":     true,
				"pageLoadStrategy":        "normal",
				"unhandledPromptBehavior": "ignore",
				"goog:loggingPrefs": map[string]any{
					"performance": "ALL",
				},
				"goog:chromeOptions": chromeOptions,
			},
		},
	}

	raw, topSessionID, err := b.sess.Do(context.Background(), http.MethodPost, "/session", payload)
	if err != nil {
		if tail := b.driver.LogTail(); tail != "" {
			return fmt.Errorf("create webdriver session: %w | chromedriver log: %s", err, tail)
		}
		return fmt.Errorf("create webdriver session: %w", err)
	}

	var created struct {
		SessionID    string `json:"sessionId"`
		Capabilities struct {
			// chromedriver publishes the browser's DevTools endpoint here. It
			// is the only way this backend can reach CDP for anything the HTTP
			// tunnel cannot express — namely event streams, which is what proxy
			// auth needs.
			ChromeOptions struct {
				DebuggerAddress string `json:"debuggerAddress"`
			} `json:"goog:chromeOptions"`
		} `json:"capabilities"`
	}
	_ = json.Unmarshal(raw, &created)

	sessionID := strings.TrimSpace(topSessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(created.SessionID)
	}
	if sessionID == "" {
		return fmt.Errorf("webdriver session id missing")
	}

	b.sess.ID = sessionID
	b.debuggerAddress = strings.TrimSpace(created.Capabilities.ChromeOptions.DebuggerAddress)
	return nil
}

// enableProxyAuth answers proxy authentication challenges over CDP.
//
// Credentials used to come from a generated MV3 extension loaded with
// --load-extension. Chrome removed that switch, so on any current build the
// extension never loaded and every authenticated proxy answered 407 — or, worse,
// before --proxy-server was made unconditional, the request quietly went out
// over the real IP instead. CDP still works, and it is the same mechanism the
// chromedp backend has always used; the only difference is that here we attach
// to a browser chromedriver owns.
func (b *webDriverBrowser) enableProxyAuth() error {
	if b.proxy == nil || strings.TrimSpace(b.proxy.Username) == "" {
		return nil
	}
	if b.debuggerAddress == "" {
		return fmt.Errorf("chromedriver reported no debuggerAddress, so proxy credentials cannot be supplied")
	}

	detach, err := cdpauth.AttachRemote(b.debuggerAddress, b.proxy.Username, b.proxy.Password, b.logger)
	if err != nil {
		return fmt.Errorf("proxy authentication: %w", err)
	}
	b.proxyAuthDetach = detach
	return nil
}

func (b *webDriverBrowser) chromeArgs() []string {
	args := []string{
		"--no-sandbox",
		"--window-size=1920,1080",
		"--disable-search-engine-choice-screen",
		"--disable-setuid-sandbox",
		"--disable-dev-shm-usage",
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
		"--renderer-process-limit=4",
		"--ignore-certificate-errors",
		"--ignore-ssl-errors",
		"--disable-blink-features=AutomationControlled",
		"--remote-allow-origins=*",
		"--start-maximized",
		// Cloudflare renders the Turnstile widget inside a *closed* shadow
		// root, which querySelectorAll and el.shadowRoot cannot see. Stealth
		// Chromium builds expose it as el.fakeShadowRoot behind this flag;
		// stock Chrome ignores the unknown feature name.
		"--enable-blink-features=FakeShadowRoot",
	}
	if !b.effectiveHeadless && runtime.GOOS != "windows" {
		args = append(args, "--window-position=-2400,-2400")
	}
	if b.effectiveHeadless {
		args = append(args, "--headless=new")
	}
	// Normalised, never the raw $LANG: a POSIX locale is not a language tag,
	// and `--accept-lang=ru_RU.UTF-8` makes Chrome send
	// `Accept-Language: ru_RU.UTF-8,ru_RU.UTF;q=0.9`, which no browser can
	// produce. See browser.AcceptLanguageFromLocale for the measurements.
	if lang := b.cfg.LanguageTag(); lang != "" {
		args = append(args, "--accept-lang="+lang, "--lang="+lang)
	}
	if ua := strings.TrimSpace(b.cfg.StartupUserAgent); ua != "" {
		args = append(args, "--user-agent="+ua)
	}
	if b.userDataDir != "" {
		args = append(args, "--user-data-dir="+b.userDataDir)
	}
	// Unconditional, and it is the only thing that routes traffic now.
	// Credentials used to come from an MV3 extension passed with
	// --load-extension, which also carried the proxy address — and this branch
	// was its `else`. Chrome has since removed --load-extension (measured on
	// Chrome 151: --proxy-server 17 hits against a local proxy,
	// --load-extension 0, with or without the DisableLoadExtension...
	// escape hatch), so that arrangement meant a proxy *with* credentials
	// passed no proxy flag at all and every request went out over the real IP,
	// succeeding with nothing in the response to show for it. Credentials are
	// now supplied over CDP instead; see enableProxyAuth.
	if b.proxy != nil && strings.TrimSpace(b.proxy.URL) != "" {
		args = append(args, "--proxy-server="+b.proxy.URL)
		args = append(args, "--"+browserpkg.WebRTCPolicyFlag+"="+browserpkg.WebRTCProxiedOnly)
	}
	args = append(args, splitChromeArgs(os.Getenv("CHROME_ARGS"))...)
	return args
}

func (b *webDriverBrowser) installStealth(ctx context.Context) error {
	// Stealth patches applied on every new document to reduce automation
	// fingerprint signals that CF Managed Challenge uses for botting decisions.
	// Covers: navigator.webdriver, real PluginArray/MimeTypeArray mimic,
	// Canvas/WebGL/Audio fingerprint noise, window.chrome, permissions quirk,
	// Notification stub, and matching sec-ch-ua userAgentData.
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

		safeDefine(navigator, 'maxTouchPoints', () => 0);
		safeDefine(navigator, 'hardwareConcurrency', () => 8);
		safeDefine(navigator, 'deviceMemory', () => 8);
		if (navigator.connection) {
			safeDefine(navigator.connection, 'rtt', () => 100);
			safeDefine(navigator.connection, 'downlink', () => 10);
			safeDefine(navigator.connection, 'effectiveType', () => '4g');
		}
		// The getter used to read navigator.languages — the very property it
		// defines — so every read recursed until the stack blew and the page got
		// a RangeError where a real browser returns an array. Measured on this
		// build: navigator.languages answered "Maximum call stack size
		// exceeded". An anti-bot reads that property early and no real browser
		// throws there.
		//
		// Read eagerly, while the property is still the native one, and then
		// **only define it when the browser has nothing to report**. Replacing a
		// real value with a guess is the worse bug of the two: this browser is
		// launched with --accept-lang and sends Accept-Language to match, so a
		// hardcoded ['en-US','en'] would contradict its own request headers —
		// the mismatch Cloudflare compares.
		let nativeLanguages = null;
		try {
			const list = navigator.languages;
			if (list && list.length) nativeLanguages = Array.prototype.slice.call(list);
		} catch (_) {}
		if (!nativeLanguages) {
			safeDefine(navigator, 'languages', () => ['en-US', 'en']);
		}

		// PluginArray / MimeTypeArray — mimic real Chrome PDF plugins so that
		// CF fingerprinting sees proper Plugin objects (not a number array).
		try {
			const makeMime = (type, suffixes, description) => {
				const mime = Object.create(MimeType.prototype);
				Object.defineProperty(mime, 'type', { get: () => type });
				Object.defineProperty(mime, 'suffixes', { get: () => suffixes });
				Object.defineProperty(mime, 'description', { get: () => description });
				return mime;
			};
			const makePlugin = (name, filename, description, mimes) => {
				const plugin = Object.create(Plugin.prototype);
				Object.defineProperty(plugin, 'name', { get: () => name });
				Object.defineProperty(plugin, 'filename', { get: () => filename });
				Object.defineProperty(plugin, 'description', { get: () => description });
				Object.defineProperty(plugin, 'length', { get: () => mimes.length });
				for (let i = 0; i < mimes.length; i++) {
					Object.defineProperty(plugin, i, { get: () => mimes[i] });
					Object.defineProperty(plugin, mimes[i].type, { get: () => mimes[i] });
					Object.defineProperty(mimes[i], 'enabledPlugin', { get: () => plugin });
				}
				return plugin;
			};
			const pdfMime = makeMime('application/pdf', 'pdf', 'Portable Document Format');
			const pluginPdfMime = makeMime('application/x-google-chrome-pdf', 'pdf', 'Portable Document Format');
			const pdfViewer = makePlugin('PDF Viewer', 'internal-pdf-viewer', 'Portable Document Format', [pdfMime, pluginPdfMime]);
			const chromePdf = makePlugin('Chrome PDF Viewer', 'internal-pdf-viewer', 'Portable Document Format', [pdfMime, pluginPdfMime]);
			const chromiumPdf = makePlugin('Chromium PDF Viewer', 'internal-pdf-viewer', 'Portable Document Format', [pdfMime, pluginPdfMime]);
			const microsoftEdgePdf = makePlugin('Microsoft Edge PDF Viewer', 'internal-pdf-viewer', 'Portable Document Format', [pdfMime, pluginPdfMime]);
			const webkitPdf = makePlugin('WebKit built-in PDF', 'internal-pdf-viewer', 'Portable Document Format', [pdfMime, pluginPdfMime]);
			const plugins = [pdfViewer, chromePdf, chromiumPdf, microsoftEdgePdf, webkitPdf];
			const pluginArray = Object.create(PluginArray.prototype);
			Object.defineProperty(pluginArray, 'length', { get: () => plugins.length });
			for (let i = 0; i < plugins.length; i++) {
				Object.defineProperty(pluginArray, i, { get: () => plugins[i] });
				Object.defineProperty(pluginArray, plugins[i].name, { get: () => plugins[i] });
			}
			pluginArray.item = (i) => plugins[i] || null;
			pluginArray.namedItem = (name) => plugins.find(p => p.name === name) || null;
			pluginArray.refresh = () => {};
			safeDefine(navigator, 'plugins', () => pluginArray);

			const mimes = [pdfMime, pluginPdfMime];
			const mimeArray = Object.create(MimeTypeArray.prototype);
			Object.defineProperty(mimeArray, 'length', { get: () => mimes.length });
			for (let i = 0; i < mimes.length; i++) {
				Object.defineProperty(mimeArray, i, { get: () => mimes[i] });
				Object.defineProperty(mimeArray, mimes[i].type, { get: () => mimes[i] });
			}
			mimeArray.item = (i) => mimes[i] || null;
			mimeArray.namedItem = (name) => mimes.find(m => m.type === name) || null;
			safeDefine(navigator, 'mimeTypes', () => mimeArray);
		} catch (_) {}

		// userAgentData — return a plausible sec-ch-ua profile (Chrome)
		try {
			// The major is read back out of the User-Agent instead of being
			// written here. A literal drifts the moment the browser is bumped, and
			// then sec-ch-ua disagrees with the UA on the same request — which is
			// the mismatch Cloudflare compares. Measured on this build before the
			// fix: UA said Chrome/146.0.0.0 while these brands said 147.
			const uaMajor = (String(navigator.userAgent).match(/Chrome\/(\d+)/) || [])[1] || '146';
			const brands = [
				{ brand: 'Not)A;Brand', version: '99' },
				{ brand: 'Google Chrome', version: uaMajor },
				{ brand: 'Chromium', version: uaMajor },
			];
			const uaData = {
				brands: brands,
				mobile: false,
				platform: 'Linux',
				getHighEntropyValues: (hints) => Promise.resolve({
					brands: brands,
					mobile: false,
					platform: 'Linux',
					platformVersion: '6.17.0',
					architecture: 'x86',
					bitness: '64',
					model: '',
					uaFullVersion: '147.0.7727.101',
					fullVersionList: brands,
					wow64: false,
				}),
				toJSON: () => ({ brands: brands, mobile: false, platform: 'Linux' }),
			};
			safeDefine(navigator, 'userAgentData', () => uaData);
		} catch (_) {}

		// Canvas fingerprint: inject tiny, deterministic-per-document noise into
		// getImageData so CF can't get a stable canvas hash from our browser.
		try {
			const noisify = (canvas, context) => {
				if (!context || typeof context.getImageData !== 'function') return;
				const orig = context.getImageData;
				const seed = (Math.random() * 1e6) | 0;
				context.getImageData = function(x, y, w, h) {
					const img = orig.apply(this, arguments);
					const data = img.data;
					for (let i = 0; i < data.length; i += 4) {
						const v = (seed + i) & 0x7;
						data[i] = data[i] ^ (v & 1);
						data[i+1] = data[i+1] ^ ((v >> 1) & 1);
						data[i+2] = data[i+2] ^ ((v >> 2) & 1);
					}
					return img;
				};
			};
			const origGetContext = HTMLCanvasElement.prototype.getContext;
			HTMLCanvasElement.prototype.getContext = function(type) {
				const ctx = origGetContext.apply(this, arguments);
				if (type === '2d') noisify(this, ctx);
				return ctx;
			};
			const origToDataURL = HTMLCanvasElement.prototype.toDataURL;
			HTMLCanvasElement.prototype.toDataURL = function() {
				try {
					const ctx = this.getContext('2d');
					if (ctx) noisify(this, ctx);
				} catch (_) {}
				return origToDataURL.apply(this, arguments);
			};
		} catch (_) {}

		// WebGL: override renderer/vendor unmasked values to look like a real
		// Intel UHD Graphics rig instead of headless SwiftShader/LLVM.
		try {
			const patchGL = (proto) => {
				if (!proto || !proto.getParameter) return;
				const orig = proto.getParameter;
				proto.getParameter = function(parameter) {
					// UNMASKED_VENDOR_WEBGL = 0x9245
					if (parameter === 0x9245) return 'Intel Inc.';
					// UNMASKED_RENDERER_WEBGL = 0x9246
					if (parameter === 0x9246) return 'Intel(R) UHD Graphics 630';
					return orig.apply(this, arguments);
				};
			};
			if (typeof WebGLRenderingContext !== 'undefined') patchGL(WebGLRenderingContext.prototype);
			if (typeof WebGL2RenderingContext !== 'undefined') patchGL(WebGL2RenderingContext.prototype);
		} catch (_) {}

		// AudioContext fingerprint noise
		try {
			if (typeof AnalyserNode !== 'undefined') {
				const orig = AnalyserNode.prototype.getFloatFrequencyData;
				AnalyserNode.prototype.getFloatFrequencyData = function(array) {
					orig.apply(this, arguments);
					for (let i = 0; i < array.length; i++) {
						array[i] = array[i] + (Math.random() - 0.5) * 1e-7;
					}
				};
			}
		} catch (_) {}

		window.chrome = window.chrome || {
			app: { isInstalled: false, InstallState: { DISABLED: 'disabled', INSTALLED: 'installed', NOT_INSTALLED: 'not_installed' }, RunningState: { CANNOT_RUN: 'cannot_run', READY_TO_RUN: 'ready_to_run', RUNNING: 'running' } },
			runtime: { OnInstalledReason: {}, OnRestartRequiredReason: {}, PlatformArch: {}, PlatformNaclArch: {}, PlatformOs: {}, RequestUpdateCheckStatus: {} },
			csi: () => ({ onloadT: Date.now(), startE: Date.now(), pageT: 0, tran: 15 }),
			loadTimes: () => ({ requestTime: Date.now() / 1000, startLoadTime: Date.now() / 1000, commitLoadTime: Date.now() / 1000, finishDocumentLoadTime: Date.now() / 1000, finishLoadTime: Date.now() / 1000, firstPaintTime: Date.now() / 1000, firstPaintAfterLoadTime: 0, navigationType: 'Other', wasFetchedViaSpdy: true, wasNpnNegotiated: true, npnNegotiatedProtocol: 'h2', wasAlternateProtocolAvailable: false, connectionInfo: 'h2' }),
		};
		if (!window.Notification) {
			window.Notification = { permission: 'default' };
		}
		if (navigator.permissions && navigator.permissions.query) {
			const originalQuery = navigator.permissions.query.bind(navigator.permissions);
			navigator.permissions.__proto__.query = (parameters) =>
				parameters && parameters.name === 'notifications'
					? Promise.resolve({ state: window.Notification.permission })
					: originalQuery(parameters);
		}
	})();`

	if _, err := b.executeCDP(context.Background(), "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": stealthScript,
	}); err != nil {
		return err
	}

	currentUA, err := b.userAgent(context.Background())
	if err != nil {
		return err
	}
	overrideUA := strings.TrimSpace(b.cfg.StartupUserAgent)
	if overrideUA == "" {
		overrideUA = scrubUserAgent(currentUA)
	}
	// Only override when it actually changes the UA — the chromedp backend has
	// always had this guard and the webdriver one did not. The call is far from
	// free: with no userAgentMetadata, Chrome re-derives its high-entropy client
	// hints from the UA string alone, and Cloudflare compares those against the
	// UA. Measured on rutracker with a stealth Chromium, this no-op override
	// (same UA in, same UA out) was the entire difference between clearing the
	// managed challenge in ~7s and looping on it forever.
	if overrideUA == "" || overrideUA == currentUA {
		return nil
	}
	if _, err := b.executeCDP(context.Background(), "Emulation.setUserAgentOverride", map[string]any{
		"userAgent": overrideUA,
		// Normalised: this value is also what `navigator.language` and
		// `navigator.languages` report back to the page.
		"acceptLanguage": firstNonEmpty(b.cfg.LanguageTag(), "en-US"),
		"platform":       runtime.GOOS,
	}); err != nil {
		// Not fatal — the browser is still usable — but per the note above this
		// is what makes managed challenges clear, so a silent failure looks like
		// "challenges suddenly stopped solving" with nothing in the log.
		b.logger.Warn("user agent override failed; managed challenges may loop until timeout", "err", err)
	}

	return nil
}

func (b *webDriverBrowser) resolve(ctx context.Context, req Request) (*ChallengeResolutionResult, string, error) {
	return browserpkg.ResolvePage(ctx, b, req)
}

// ---------- browser.Page ----------

func (b *webDriverBrowser) SetMediaBlocked(ctx context.Context, blocked bool) error {
	urls := make([]string, 0, len(blockedURLs))
	if blocked {
		for _, pattern := range blockedURLs {
			urls = append(urls, normalizeBlockedPattern(pattern))
		}
	}
	if _, err := b.executeCDP(ctx, "Network.enable", map[string]any{}); err != nil {
		return err
	}
	_, err := b.executeCDP(ctx, "Network.setBlockedURLs", map[string]any{"urls": urls})
	return err
}

func (b *webDriverBrowser) Navigate(ctx context.Context, req Request) error {
	return b.navigate(ctx, req)
}

func (b *webDriverBrowser) SetPageCookies(ctx context.Context, rawURL string, cookies []Cookie) error {
	return b.sess.SetCookies(ctx, rawURL, cookies)
}

func (b *webDriverBrowser) Title(ctx context.Context) (string, error) { return b.sess.Title(ctx) }

func (b *webDriverBrowser) SelectorExists(ctx context.Context, selector string) (bool, error) {
	return b.sess.SelectorExists(ctx, selector)
}

func (b *webDriverBrowser) HTML(ctx context.Context) (string, error) { return b.sess.HTML(ctx) }

func (b *webDriverBrowser) CurrentURL(ctx context.Context) (string, error) { return b.sess.URL(ctx) }

func (b *webDriverBrowser) PageUserAgent(ctx context.Context) (string, error) {
	return b.userAgent(ctx)
}

func (b *webDriverBrowser) PageCookies(ctx context.Context, _ string) ([]Cookie, error) {
	return b.sess.Cookies(ctx)
}

func (b *webDriverBrowser) Screenshot(ctx context.Context) (string, error) {
	return b.sess.Screenshot(ctx)
}

func (b *webDriverBrowser) ChallengePresent(ctx context.Context) (bool, error) {
	return b.challengePresent(ctx)
}

func (b *webDriverBrowser) SolveChallenge(ctx context.Context, watch *browserpkg.ClearanceWatch) error {
	return b.solveChallenge(ctx, watch)
}

func (b *webDriverBrowser) DocumentReady(ctx context.Context) (bool, error) {
	return b.sess.ExecuteBool(ctx, browserpkg.DocumentReadyScript)
}

func (b *webDriverBrowser) DocumentResponse(ctx context.Context, currentURL string) (documentResponse, error) {
	return b.documentResponse(ctx, currentURL)
}

func (b *webDriverBrowser) ApplyTurnstileToken(ctx context.Context, req Request, result *ChallengeResolutionResult) error {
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

func (b *webDriverBrowser) Evaluate(ctx context.Context, expression string, out any) error {
	return b.sess.Evaluate(ctx, expression, out)
}

func (b *webDriverBrowser) ClickWidget(ctx context.Context) error {
	if err := b.mouseWiggle(ctx); err != nil {
		return err
	}
	clicked, diag := b.sess.ClickTurnstileCheckbox(ctx, b.logger)
	b.logger.Debug("widget checkbox", "clicked", clicked, "diag", diag)
	if clicked {
		return nil
	}
	// A patched Chrome sometimes finds the checkbox and cannot click it.
	frame, ok := b.challengeFrameTarget(ctx)
	if !ok {
		return nil
	}
	targets := []clickTarget{frame}
	if mirrored, err := b.sess.ExecuteBool(ctx, browserpkg.RightToLeftScript); err == nil && mirrored {
		browserpkg.MarkMirrored(targets)
	}
	return b.clickAt(ctx, clickPointsForTarget(targets[0])[0])
}

func (b *webDriverBrowser) PageLogger() Logger      { return b.logger }
func (b *webDriverBrowser) LogHTMLConfigured() bool { return b.cfg.LogHTML }

func (b *webDriverBrowser) navigate(ctx context.Context, req Request) error {
	targetURL := req.URL
	if strings.EqualFold(req.Method, "POST") {
		htmlDoc := buildPostFormHTML(req.URL, req.PostData)
		targetURL = "data:text/html;charset=utf-8," + url.PathEscape(htmlDoc)
	}
	_, _, err := b.sess.Do(ctx, http.MethodPost, b.sess.Path("/url"), map[string]any{"url": targetURL})
	return err
}

func (b *webDriverBrowser) solveChallenge(ctx context.Context, watch *browserpkg.ClearanceWatch) error {
	b.debugChallengeState(ctx, "challenge-detected")

	// Seed some mouse activity up front. CF Managed Challenge requires
	// human-like mouse movement signals before it will auto-resolve.
	_ = b.mouseWiggle(ctx)

	// Managed Challenge Invisible: page shows "Verifying..." with no
	// interactive Turnstile/checkbox — only helper links (refresh, docs).
	// Clicking those just refreshes the page and restarts the loop. If we
	// see this pattern for N consecutive attempts, bail out fast so the
	// client can fall back rather than burn the full 90s timeout.
	const passiveBailout = 3
	attempt := 0
	passiveStreak := 0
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
		cleared, err := b.waitChallengeGone(ctx, time.Second)
		if err != nil {
			return err
		}
		if cleared {
			return nil
		}

		targets, _ := b.clickTargets(ctx)
		relevant := relevantChallengeTargets(targets)
		fallback := fallbackChallengeTargets(targets)
		if len(relevant) == 0 && len(fallback) == 0 {
			passiveStreak++
			b.logger.Debug("managed challenge: no interactive controls",
				"attempt", attempt, "passive_streak", passiveStreak)
			if passiveStreak >= passiveBailout {
				// Deliberately does not blame the fingerprint any more. It used
				// to, and was wrong every time: the controls were there, we
				// simply could not see them once FakeShadowRoot disappeared from
				// Chrome. clickTargets now asks the driver for closed shadow
				// roots, so reaching this really does mean no controls exist.
				return fmt.Errorf("managed challenge still present after %d attempts with no interactive controls", passiveStreak)
			}
			// Passive managed challenge: give CF more time with mouse
			// activity instead of clicking unrelated page links.
			_ = b.mouseWiggle(ctx)
			if err := sleepContext(ctx, 3*time.Second); err != nil {
				return err
			}
			continue
		}
		passiveStreak = 0

		b.logger.Debug("timeout waiting for challenge to clear", "attempt", attempt)
		_ = b.clickVerify(ctx, 1)
	}
}

// mouseWiggle dispatches a short sequence of mouseMoved CDP events to
// simulate human-like mouse activity. CF Managed Challenge checks for mouse
// movement before auto-resolving; a purely static browser gets stuck.
func (b *webDriverBrowser) mouseWiggle(ctx context.Context) error {
	pts := []struct{ x, y float64 }{
		{120, 180}, {260, 240}, {400, 300}, {540, 340},
		{620, 280}, {480, 220}, {340, 260}, {200, 320},
	}
	for _, p := range pts {
		if _, err := b.executeCDP(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type":   "mouseMoved",
			"x":      p.x,
			"y":      p.y,
			"button": "none",
		}); err != nil {
			return err
		}
		if err := sleepContext(ctx, 40*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func (b *webDriverBrowser) resolveTurnstileToken(ctx context.Context, tabs int) (string, error) {
	for _, selector := range turnstileSelectors {
		exists, err := b.sess.SelectorExists(ctx, selector)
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

func (b *webDriverBrowser) clickVerify(ctx context.Context, tabs int) error {
	b.debugChallengeState(ctx, "before-click-verify")
	_ = b.switchToDefaultContent(ctx)

	// Ordered most specific first, and stopped as soon as the challenge clears.
	//
	// The Turnstile widget used to come *last*, which was harmless only because
	// nothing could find it: with the widget invisible, the earlier steps were
	// all there was. Now that clickTargets reaches into closed shadow roots, the
	// old order actively hurts — clickTabbableChallengeTarget picks the first
	// tabbable element on the page, and on a bare interstitial that is the
	// "Cloudflare" footer link. Every attempt clicked a link to cloudflare.com
	// before ever trying the checkbox.
	//
	// The key sequence stays last for the same reason: Tab-then-Space aims at
	// whatever happens to be focusable rather than at the widget.
	steps := []struct {
		name string
		run  func(context.Context) (bool, error)
	}{
		{"turnstile checkbox", b.clickTurnstileCheckbox},
		{"challenge iframe", b.clickChallengeIframes},
		{"verify-human button", b.clickVerifyHumanButton},
		{"verify buttons", b.clickVerifyButtons},
		{"tabbable target", func(ctx context.Context) (bool, error) {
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
		cleared, err := b.waitChallengeClear(ctx, 1500*time.Millisecond)
		if err == nil && cleared {
			b.logger.Debug("challenge cleared", "step", step.name)
			_ = b.switchToDefaultContent(ctx)
			b.debugChallengeState(ctx, "after-click-verify")
			return nil
		}
	}

	if err := b.runWebDriverKeySequence(ctx, tabs); err != nil {
		b.logger.Debug("cloudflare verify key sequence failed", "err", err)
	}

	_ = b.switchToDefaultContent(ctx)
	b.debugChallengeState(ctx, "after-click-verify")
	return sleepContext(ctx, 2*time.Second)
}

func (b *webDriverBrowser) runWebDriverKeySequence(ctx context.Context, tabs int) error {
	if err := b.prepareWebDriverInput(ctx); err != nil {
		return err
	}

	keyActions := make([]map[string]any, 0, 2*max(tabs, 1)+3)
	keyActions = append(keyActions, map[string]any{"type": "pause", "duration": 5000})
	for i := 0; i < max(tabs, 1); i++ {
		keyActions = append(keyActions,
			map[string]any{"type": "keyDown", "value": webdriverTabKey},
			map[string]any{"type": "keyUp", "value": webdriverTabKey},
			map[string]any{"type": "pause", "duration": 100},
		)
	}
	keyActions = append(keyActions,
		map[string]any{"type": "pause", "duration": 1000},
		map[string]any{"type": "keyDown", "value": " "},
		map[string]any{"type": "keyUp", "value": " "},
	)

	if err := b.performActions(ctx, []map[string]any{
		{
			"type":    "key",
			"id":      "keyboard",
			"actions": keyActions,
		},
	}); err != nil {
		return err
	}
	return b.releaseActions(ctx)
}

func (b *webDriverBrowser) prepareWebDriverInput(ctx context.Context) error {
	_, _ = b.executeCDP(ctx, "Page.bringToFront", map[string]any{})
	_, _ = b.executeCDP(ctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
	_, _ = b.sess.Execute(ctx, `(() => {
		try { window.focus(); } catch (_) {}
		try {
			if (document.body && typeof document.body.focus === 'function') {
				document.body.focus();
			}
		} catch (_) {}
		return document.hasFocus ? document.hasFocus() : true;
	})()`)
	return nil
}

func (b *webDriverBrowser) clickTabbableChallengeTarget(ctx context.Context, tabs int) (bool, error) {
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

	if target.Visible && target.Width > 0 && target.Height > 0 {
		for _, candidate := range clickPointsForTarget(target) {
			if err := b.clickAt(ctx, candidate); err == nil {
				return true, nil
			}
		}
	}

	if err := b.performActions(ctx, []map[string]any{
		{
			"type": "key",
			"id":   "keyboard",
			"actions": []map[string]any{
				{"type": "keyDown", "value": " "},
				{"type": "keyUp", "value": " "},
			},
		},
	}); err != nil {
		return false, err
	}
	_ = b.releaseActions(ctx)
	return true, nil
}

func (b *webDriverBrowser) focusTarget(ctx context.Context, target clickTarget) error {
	script := browserpkg.FocusTargetScript(target)

	_, err := b.sess.Execute(ctx, script)
	return err
}

func (b *webDriverBrowser) focusHelperButton(ctx context.Context) error {
	_, err := b.sess.Execute(ctx, browserpkg.FocusHelperScript)
	return err
}

func (b *webDriverBrowser) clickVerifyButtons(ctx context.Context) (bool, error) {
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

func (b *webDriverBrowser) clickVerifyHumanButton(ctx context.Context) (bool, error) {
	const script = `(() => {
		const node = document.evaluate(
			"//input[@type='button' and @value='Verify you are human']",
			document,
			null,
			XPathResult.FIRST_ORDERED_NODE_TYPE,
			null
		).singleNodeValue;
		if (!node || !node.getBoundingClientRect) return null;
		const rect = node.getBoundingClientRect();
		return {
			kind: "input",
			tag: (node.tagName || "").toLowerCase(),
			type: node.getAttribute ? (node.getAttribute("type") || "") : "",
			text: node.value || "",
			id: node.id || "",
			name: node.getAttribute ? (node.getAttribute("name") || "") : "",
			title: node.getAttribute ? (node.getAttribute("title") || "") : "",
			ariaLabel: node.getAttribute ? (node.getAttribute("aria-label") || "") : "",
			role: node.getAttribute ? (node.getAttribute("role") || "") : "",
			className: typeof node.className === "string" ? node.className : "",
			tabIndex: typeof node.tabIndex === "number" ? node.tabIndex : -1,
			disabled: !!node.disabled || (node.getAttribute && node.getAttribute("aria-disabled") === "true"),
			src: "",
			left: rect.left,
			top: rect.top,
			width: rect.width,
			height: rect.height,
			visible: rect.width > 0 && rect.height > 0
		};
	})()`

	raw, err := b.sess.Execute(ctx, script)
	if err != nil {
		return false, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return false, nil
	}

	var target clickTarget
	if err := json.Unmarshal(raw, &target); err != nil {
		return false, err
	}
	for _, candidate := range clickPointsForTarget(target) {
		if err := b.clickAt(ctx, candidate); err == nil {
			return true, nil
		}
	}
	return false, nil
}

func (b *webDriverBrowser) clickChallengeIframes(ctx context.Context) (bool, error) {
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

func (b *webDriverBrowser) clickAt(ctx context.Context, p point) error {
	return b.performActions(ctx, []map[string]any{
		{
			"type": "pointer",
			"id":   "mouse",
			"parameters": map[string]any{
				"pointerType": "mouse",
			},
			"actions": []map[string]any{
				{
					"type":     "pointerMove",
					"duration": 0,
					"x":        int(p.X),
					"y":        int(p.Y),
					"origin":   "viewport",
				},
				{"type": "pause", "duration": 150},
				{"type": "pointerDown", "button": 0},
				{"type": "pointerUp", "button": 0},
			},
		},
	})
}

func (b *webDriverBrowser) waitChallengeClear(ctx context.Context, d time.Duration) (bool, error) {
	if err := sleepContext(ctx, d); err != nil {
		return false, err
	}
	found, err := b.challengePresent(ctx)
	if err != nil {
		return false, err
	}
	return !found, nil
}

func (b *webDriverBrowser) waitChallengeGone(ctx context.Context, d time.Duration) (bool, error) {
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

func (b *webDriverBrowser) clickTargets(ctx context.Context) ([]clickTarget, error) {
	raw, err := b.sess.Execute(ctx, browserpkg.ClickTargetsScript)
	if err != nil {
		return nil, err
	}

	var targets []clickTarget
	if len(raw) == 0 || string(raw) == "null" {
		targets = nil
	} else if err := json.Unmarshal(raw, &targets); err != nil {
		return nil, err
	}

	// The page-side walk above cannot see a Turnstile widget: Cloudflare hides
	// it in a *closed* shadow root, and the escape hatch this backend used to
	// rely on — --enable-blink-features=FakeShadowRoot exposing
	// el.fakeShadowRoot — no longer exists in Chrome. Measured on Chrome 151:
	// attach a closed root to a fresh element with the flag passed and
	// .fakeShadowRoot is still undefined. The symptom was total, not partial:
	// clickTargets returned [] on every interactive challenge, solveChallenge
	// found no controls three times running and gave up blaming the fingerprint.
	//
	// The driver still hands the root over, so ask it instead. Appending rather
	// than replacing keeps the ladder in solveChallenge working unchanged.
	//
	// Gated on a challenge actually being on screen, because the walk costs one
	// round-trip per element: a challenge interstitial is ~46 nodes and the
	// widget turns up around the 24th, but clickTargets also runs on the real
	// page afterwards, where the same walk burned its entire 400-node cap to
	// find something that was never there.
	if !slices.ContainsFunc(targets, browserpkg.IsChallengeIframeTarget) {
		if present, err := b.challengePresent(ctx); err == nil && present {
			if frame, ok := b.challengeFrameTarget(ctx); ok {
				targets = append(targets, frame)
			}
		}
	}
	if slices.ContainsFunc(targets, browserpkg.IsChallengeIframeTarget) {
		if mirrored, err := b.sess.ExecuteBool(ctx, browserpkg.RightToLeftScript); err == nil && mirrored {
			browserpkg.MarkMirrored(targets)
		}
	}
	return targets, nil
}

// challengeFrameTarget finds the Turnstile iframe through the shadow-root
// endpoints and describes it the way the page-side walker would have.
//
// Every failure is silent and reported as "not found": this runs on a page that
// may legitimately carry no widget at all, and a passive challenge must stay a
// passive challenge rather than becoming an error.
func (b *webDriverBrowser) challengeFrameTarget(ctx context.Context) (clickTarget, bool) {
	frame, walked, err := b.sess.FindThroughShadowDOM(ctx, w3c.ChallengeFrameSelector)
	if err != nil {
		b.logger.Debug("shadow walk for the challenge frame failed", "walked", walked, "err", err)
		return clickTarget{}, false
	}
	if frame == "" {
		return clickTarget{}, false
	}

	x, y, width, height, err := b.sess.ElementRect(ctx, frame)
	if err != nil || width <= 0 || height <= 0 {
		b.logger.Debug("challenge frame has no usable rect", "err", err, "width", width, "height", height)
		return clickTarget{}, false
	}

	src, _ := b.sess.ElementAttribute(ctx, frame, "src")
	id, _ := b.sess.ElementAttribute(ctx, frame, "id")
	title, _ := b.sess.ElementAttribute(ctx, frame, "title")
	b.logger.Debug("challenge frame found through a closed shadow root",
		"walked", walked, "id", id, "rect", fmt.Sprintf("(%.0f,%.0f %.0fx%.0f)", x, y, width, height))

	return clickTarget{
		Kind:    "iframe",
		Tag:     "iframe",
		ID:      id,
		Title:   title,
		Src:     src,
		Left:    x,
		Top:     y,
		Width:   width,
		Height:  height,
		Visible: true,
	}, true
}

func (b *webDriverBrowser) debugChallengeState(ctx context.Context, stage string) {
	activeElement, _ := b.sess.ExecuteString(ctx, browserpkg.ActiveElementScript)
	hasFocus, _ := b.sess.ExecuteBool(ctx, browserpkg.HasFocusScript)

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

func (b *webDriverBrowser) challengePresent(ctx context.Context) (bool, error) {
	// The challenge runtime is the authority here; the title and the selectors
	// below are fallbacks. See ChallengeTitles for why a title cannot carry
	// this: Cloudflare serves the interstitial in the browser's own language.
	if marked, err := b.sess.ExecuteBool(ctx, browserpkg.ChallengeMarkerScript); err == nil {
		if marked {
			return true, nil
		}
	} else {
		b.logger.Debug("challenge marker probe failed", "err", err)
	}

	title, err := b.sess.Title(ctx)
	if err != nil {
		return false, err
	}
	for _, challengeTitle := range challengeTitles {
		if strings.EqualFold(title, challengeTitle) {
			return true, nil
		}
	}
	for _, selector := range challengeSelectors {
		exists, err := b.sess.SelectorExists(ctx, selector)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

func (b *webDriverBrowser) readInputValue(ctx context.Context, selector string) (string, error) {
	return b.sess.ExecuteString(ctx, fmt.Sprintf(`(() => {
		const el = document.querySelector(%q);
		return el ? (el.value || '') : '';
	})()`, selector))
}

func (b *webDriverBrowser) userAgent(ctx context.Context) (string, error) {
	if strings.TrimSpace(b.cachedUserAgent) != "" {
		return b.cachedUserAgent, nil
	}

	ua, err := b.sess.ExecuteString(ctx, `navigator.userAgent`)
	if err != nil {
		return "", err
	}
	b.cachedUserAgent = scrubUserAgent(ua)
	return b.cachedUserAgent, nil
}

func (b *webDriverBrowser) executeCDP(ctx context.Context, cmd string, params map[string]any) (json.RawMessage, error) {
	raw, _, err := b.sess.Do(ctx, http.MethodPost, b.sess.Path("/goog/cdp/execute"), map[string]any{
		"cmd":    cmd,
		"params": params,
	})
	return raw, err
}

func (b *webDriverBrowser) performActions(ctx context.Context, actions []map[string]any) error {
	_, _, err := b.sess.Do(ctx, http.MethodPost, b.sess.Path("/actions"), map[string]any{
		"actions": actions,
	})
	return err
}

func (b *webDriverBrowser) releaseActions(ctx context.Context) error {
	_, _, err := b.sess.Do(ctx, http.MethodDelete, b.sess.Path("/actions"), nil)
	return err
}

// switchToFrameIndex enters the Nth frame of the current browsing context.
// WebDriver scopes script evaluation and pointer coordinates to whatever
// context is current, which is what makes the checkbox reachable at all.
func (b *webDriverBrowser) switchToFrameIndex(ctx context.Context, index int) error {
	_, _, err := b.sess.Do(ctx, http.MethodPost, b.sess.Path("/frame"), map[string]any{
		"id": index,
	})
	return err
}

// frameCount reports how many frames the current context holds.
func (b *webDriverBrowser) frameCount(ctx context.Context) (int, error) {
	raw, err := b.sess.Execute(ctx, `(() => window.frames ? window.frames.length : 0)()`)
	if err != nil {
		return 0, err
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// maxCheckboxFrameDepth bounds the frame walk. Turnstile nests its widget one
// or two frames deep; the bound is there so a page that frames itself cannot
// spend the whole solve budget on a descent.
const maxCheckboxFrameDepth = 3

// clickTurnstileCheckbox finds the widget's own <input type="checkbox"> and
// clicks it where it actually is, descending into frames to do so.
//
// This step did not exist, and its absence is why the click path could not
// solve an interactive challenge. The collector walks the document and its
// shadow roots but never an iframe's content document, and Turnstile renders
// its checkbox inside a cross-origin frame — so the one element worth clicking
// was invisible to every heuristic, while the interstitial's branding link was
// visible to one of them. Clicking the iframe's box from the outside, which is
// what the existing step does, aims at where the checkbox is *expected* to be;
// this aims at where it reports itself to be.
//
// The caller is responsible for returning to the default context: every path
// out of here leaves the session wherever the walk ended, and clickVerify
// already calls switchToDefaultContent around its steps.
func (b *webDriverBrowser) clickTurnstileCheckbox(ctx context.Context) (bool, error) {
	_ = b.switchToDefaultContent(ctx)
	clicked, err := b.clickCheckboxInContext(ctx, 0)
	_ = b.switchToDefaultContent(ctx)
	return clicked, err
}

func (b *webDriverBrowser) clickCheckboxInContext(ctx context.Context, depth int) (bool, error) {
	if depth > maxCheckboxFrameDepth {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	targets, err := b.clickTargets(ctx)
	if err == nil {
		for _, target := range targets {
			if !browserpkg.IsTurnstileCheckboxTarget(target) {
				continue
			}
			// The widget sets aria-checked the moment the click lands, long
			// before the page navigates away. Clicking again in that window is
			// at best wasted and at worst reads as a double-click.
			if browserpkg.TargetAlreadyChecked(target) {
				b.logger.Debug("turnstile checkbox already checked", "target", summarizeClickTarget(target))
				return true, nil
			}
			for _, candidate := range clickPointsForTarget(target) {
				if err := b.clickAt(ctx, candidate); err != nil {
					b.logger.Debug("turnstile checkbox click failed", "target", summarizeClickTarget(target), "err", err)
					continue
				}
				b.logger.Info("clicked the turnstile checkbox", "depth", depth, "target", summarizeClickTarget(target))
				return true, nil
			}
		}
	} else {
		b.logger.Debug("collecting click targets failed", "depth", depth, "err", err)
	}

	frames, err := b.frameCount(ctx)
	if err != nil || frames == 0 {
		return false, nil
	}
	for i := 0; i < frames; i++ {
		if err := b.switchToFrameIndex(ctx, i); err != nil {
			b.logger.Debug("switching into frame failed", "index", i, "depth", depth, "err", err)
			continue
		}
		clicked, err := b.clickCheckboxInContext(ctx, depth+1)
		if clicked || err != nil {
			return clicked, err
		}
		// Back out to this level before trying the next sibling: a frame
		// switch is absolute, so there is no "parent" to step up to without
		// re-walking from the top.
		if err := b.returnToDepth(ctx, depth); err != nil {
			return false, err
		}
	}
	return false, nil
}

// returnToDepth re-enters the frame chain from the document root. WebDriver
// has no "switch to parent" that survives a cross-origin hop reliably, and the
// walk only ever descends by index, so replaying the descent is both correct
// and cheap at these depths.
func (b *webDriverBrowser) returnToDepth(ctx context.Context, depth int) error {
	if err := b.switchToDefaultContent(ctx); err != nil {
		return err
	}
	for i := 0; i < depth; i++ {
		if err := b.switchToFrameIndex(ctx, 0); err != nil {
			return err
		}
	}
	return nil
}

func (b *webDriverBrowser) switchToDefaultContent(ctx context.Context) error {
	_, _, err := b.sess.Do(ctx, http.MethodPost, b.sess.Path("/frame"), map[string]any{
		"id": nil,
	})
	return err
}

func (b *webDriverBrowser) documentResponse(ctx context.Context, currentURL string) (documentResponse, error) {
	entries, err := b.performanceLog(ctx)
	if err != nil {
		return documentResponse{}, err
	}

	type responsePayload struct {
		URL     string         `json:"url"`
		Status  int            `json:"status"`
		Headers map[string]any `json:"headers"`
	}
	type paramsEnvelope struct {
		Type     string          `json:"type"`
		Response responsePayload `json:"response"`
	}
	type messageEnvelope struct {
		Message struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		} `json:"message"`
	}
	type performanceEntry struct {
		Message string `json:"message"`
	}

	for i := len(entries) - 1; i >= 0; i-- {
		var item performanceEntry
		if err := json.Unmarshal(entries[i], &item); err != nil || strings.TrimSpace(item.Message) == "" {
			continue
		}

		var message messageEnvelope
		if err := json.Unmarshal([]byte(item.Message), &message); err != nil {
			continue
		}
		if message.Message.Method != "Network.responseReceived" {
			continue
		}

		var params paramsEnvelope
		if err := json.Unmarshal(message.Message.Params, &params); err != nil {
			continue
		}
		if !strings.EqualFold(params.Type, "Document") {
			continue
		}
		if currentURL != "" && params.Response.URL != "" && !urlsEquivalent(currentURL, params.Response.URL) {
			continue
		}

		return documentResponse{
			URL:     params.Response.URL,
			Status:  params.Response.Status,
			Headers: normalizeResponseHeaders(params.Response.Headers),
		}, nil
	}

	return documentResponse{}, nil
}

func (b *webDriverBrowser) performanceLog(ctx context.Context) ([]json.RawMessage, error) {
	paths := b.performanceLogPaths()

	var lastErr error
	for _, path := range paths {
		raw, _, err := b.sess.Do(ctx, http.MethodPost, path, map[string]any{"type": "performance"})
		if err != nil {
			lastErr = err
			continue
		}
		b.perfLogPath = path

		var entries []json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, err
		}
		return entries, nil
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

func (b *webDriverBrowser) performanceLogPaths() []string {
	defaults := []string{
		b.sess.Path("/se/log"),
		b.sess.Path("/log"),
	}
	if strings.TrimSpace(b.perfLogPath) == "" {
		return defaults
	}

	paths := make([]string, 0, len(defaults))
	paths = append(paths, b.perfLogPath)
	for _, path := range defaults {
		if path != b.perfLogPath {
			paths = append(paths, path)
		}
	}
	return paths
}

func (b *webDriverBrowser) prepareHeadlessMode(ctx context.Context) (bool, string, error) {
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

func (b *webDriverBrowser) startDisplay(ctx context.Context, xvfbPath string) (string, error) {
	proc, display, err := browserpkg.StartXvfb(ctx, xvfbPath)
	if err != nil {
		return "", err
	}
	b.xvfbProc = proc
	return display, nil
}

func (b *webDriverBrowser) stopDisplay() {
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

func (b *webDriverBrowser) prepareUserDataDir() error {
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

func (b *webDriverBrowser) cleanupUserDataDir() {
	if b.keepUserDataDir || strings.TrimSpace(b.userDataDir) == "" {
		return
	}
	_ = os.RemoveAll(b.userDataDir)
	b.userDataDir = ""
}

func splitChromeArgs(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	fields := strings.Fields(raw)
	args := make([]string, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if strings.HasPrefix(field, "--") {
			args = append(args, field)
		}
	}
	return args
}
