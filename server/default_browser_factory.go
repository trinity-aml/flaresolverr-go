package flaresolverr

import (
	"context"
	"fmt"
	"strings"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
	chromedpbackend "github.com/trinity-aml/flaresolverr-go/server/browser/chromedp"
	geckodriverbackend "github.com/trinity-aml/flaresolverr-go/server/browser/geckodriver"
	webdriverbackend "github.com/trinity-aml/flaresolverr-go/server/browser/webdriver"
)

type defaultBrowserFactory struct {
	countries browserpkg.Countries
}

// fitAddress sets the time zone and the language, those of the browser's address
// if the config leaves them to it.
func (f *defaultBrowserFactory) fitAddress(ctx context.Context, cfg Config, proxy *Proxy, browserCfg *browserpkg.Config) {
	timezone, language := isAuto(cfg.BrowserTimezone), isAuto(cfg.BrowserLanguage)
	if !timezone {
		browserCfg.Timezone = strings.TrimSpace(cfg.BrowserTimezone)
	}
	if !language {
		browserCfg.Language = browserpkg.AcceptLanguageFromLocale(cfg.BrowserLanguage)
	}
	if !timezone && !language {
		return
	}
	country := f.countries.Of(ctx, proxy, cfg.Logger)
	if country == nil {
		return
	}
	if timezone {
		browserCfg.Timezone = country.Timezone
	}
	if language {
		browserCfg.Language = country.Language
	}
}

func (f *defaultBrowserFactory) New(ctx context.Context, cfg Config, proxy *Proxy) (browserClient, error) {
	cfg = cfg.withDefaults()
	browserCfg := browserpkg.Config{
		BrowserPath:         cfg.BrowserPath,
		DriverPath:          cfg.DriverPath,
		Headless:            cfg.Headless,
		StartupUserAgent:    cfg.StartupUserAgent,
		LogHTML:             cfg.LogHTML,
		DebugLogging:        cfg.DebugLogging,
		DisableMedia:        cfg.DisableMedia,
		DriverCacheDir:      cfg.DriverCacheDir,
		DriverAutoDownload:  cfg.DriverAutoDownload,
		ChromeForTestingURL: cfg.ChromeForTestingURL,
		Logger:              cfg.Logger,
	}

	// Validated once here rather than per backend, so an unusable proxy fails
	// the same way everywhere instead of each engine deciding for itself
	// whether to quietly go direct. See browserpkg.ValidateProxy.
	if err := browserpkg.ValidateProxy(proxy); err != nil {
		return nil, fmt.Errorf("unusable proxy: %w (refusing to fall back to a direct connection)", err)
	}

	backend := resolveBrowserBackend(cfg)
	cfg.Logger.Info("selected browser backend", "backend", backend)
	f.fitAddress(ctx, cfg, proxy, &browserCfg)

	switch backend {
	case "geckodriver":
		return newGeckoDriverBackend(ctx, cfg, browserCfg, proxy)
	case "chromedriver":
		return newChromeDriverBackend(ctx, cfg, browserCfg, proxy)
	}
	return nil, fmt.Errorf("unknown browser backend %q", backend)
}

// resolveBrowserBackend picks a concrete backend for the current config.
// Explicit `browser_backend` wins; in auto mode we infer from the configured
// browser binary name.
func resolveBrowserBackend(cfg Config) string {
	switch canonicalBrowserBackend(cfg.BrowserBackend) {
	case "geckodriver":
		return "geckodriver"
	case "chromedriver":
		return "chromedriver"
	}
	if isFirefoxBinary(cfg.BrowserPath) {
		return "geckodriver"
	}
	if strings.TrimSpace(cfg.BrowserPath) == "" && findFirefoxBinary() != "" && findChromeBinary() == "" {
		return "geckodriver"
	}
	return "chromedriver"
}

func newGeckoDriverBackend(ctx context.Context, cfg Config, browserCfg browserpkg.Config, proxy *Proxy) (browserClient, error) {
	if strings.TrimSpace(browserCfg.BrowserPath) == "" {
		if detected := findFirefoxBinary(); detected != "" {
			browserCfg.BrowserPath = detected
			cfg.Logger.Info("detected firefox/camoufox binary", "path", browserCfg.BrowserPath)
		}
	}
	if strings.TrimSpace(browserCfg.DriverPath) == "" {
		path, err := resolveGeckoDriverPath(cfg)
		if err != nil {
			cfg.Logger.Warn("geckodriver auto-download failed", "err", err)
		}
		if strings.TrimSpace(path) != "" {
			browserCfg.DriverPath = path
			cfg.Logger.Info("using geckodriver", "path", browserCfg.DriverPath)
		}
	}
	if strings.TrimSpace(browserCfg.DriverPath) == "" {
		return nil, fmt.Errorf("geckodriver not found; set driver_path or enable driver_auto_download")
	}
	if strings.TrimSpace(browserCfg.BrowserPath) == "" {
		return nil, fmt.Errorf("firefox/camoufox binary not found; set browser_path or install camoufox")
	}
	return geckodriverbackend.NewGeckoDriver(ctx, browserCfg, proxy)
}

func newChromeDriverBackend(ctx context.Context, cfg Config, browserCfg browserpkg.Config, proxy *Proxy) (browserClient, error) {
	// Mirrors the geckodriver branch: each backend resolves its own browser, so
	// neither can be handed the other engine's binary by a shared default.
	if strings.TrimSpace(browserCfg.BrowserPath) == "" {
		if detected := findChromeBinary(); detected != "" {
			browserCfg.BrowserPath = detected
			cfg.Logger.Info("detected chrome binary", "path", browserCfg.BrowserPath)
		}
	}

	driverPath, err := resolveChromeDriverPath(cfg)
	if err != nil {
		cfg.Logger.Warn("webdriver backend unavailable; falling back to chromedp backend", "err", err)
		return chromedpbackend.NewChromedp(ctx, browserCfg, proxy)
	}
	if driverPath != "" {
		browserCfg.DriverPath = driverPath
		cfg.Logger.Info("using webdriver backend with patched chromedriver", "driver_path", browserCfg.DriverPath)
		return webdriverbackend.NewWebDriver(ctx, browserCfg, proxy)
	}
	cfg.Logger.Warn("chromedriver not found; falling back to chromedp backend")
	return chromedpbackend.NewChromedp(ctx, browserCfg, proxy)
}
