package browser

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// A POSIX locale is not a language tag, and passing one through was producing a
// header no browser can send. Measured against this browser build through a
// local echo server, before the fix:
//
//	--accept-lang=ru_RU.UTF-8  ->  Accept-Language: ru_RU.UTF-8,ru_RU.UTF;q=0.9
//	--accept-lang=ru-RU        ->  Accept-Language: ru-RU,ru;q=0.9
//
// The production box's system locale is ru_RU.UTF-8, so every challenge it has
// ever been served carried the first form.
func TestAPosixLocaleBecomesALanguageTag(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"ru_RU.UTF-8", "ru-RU"}, // the production value
		{"en_US.UTF-8", "en-US"},
		{"ru_RU", "ru-RU"},
		{"ru_ru", "ru-RU"}, // region is upper-cased, language lower-cased
		{"RU", "ru"},
		{"de_DE@euro", "de-DE"},      // locale modifier dropped
		{"zh_Hans_CN", "zh-Hans-CN"}, // a 4-letter script subtag is not a region
		{" ru_RU.UTF-8 ", "ru-RU"},
		// Already a header value: reduced to the primary tag, because Chrome
		// appends its own fallback and would emit ru-RU,ru;q=0.9,ru;q=0.9;q=0.8.
		{"ru-RU,ru;q=0.9", "ru-RU"},
		// Nothing usable: the callers have their own fallback, and inventing a
		// language for a host that declined to state one is worse.
		{"", ""},
		{"C", ""},
		{"POSIX", ""},
		{"c", ""},
	} {
		if got := AcceptLanguageFromLocale(tc.in); got != tc.want {
			t.Errorf("AcceptLanguageFromLocale(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The invariant that actually protects the header, stated separately from the
// table because it also closes an injection route: $LANG reaches a Chrome
// command line, so a value carrying a space or a dash could add a flag.
func TestTheTagNeverCarriesLocaleOrHeaderSyntax(t *testing.T) {
	for _, in := range []string{
		"ru_RU.UTF-8", "en_US.iso88591", "de_DE@euro", "ru-RU,ru;q=0.9",
		"ru_RU.UTF-8 --disable-web-security", "../../etc/passwd",
		"--headless", "ru;q=0.9", "'; rm -rf /", "ru_RU.UTF-8\nen_US",
	} {
		got := AcceptLanguageFromLocale(in)
		if got == "" {
			continue // rejected outright, which is the safe answer
		}
		if strings.ContainsAny(got, "_.@,; \t\n\"'/\\") {
			t.Errorf("AcceptLanguageFromLocale(%q) = %q, which still carries locale, header or shell syntax", in, got)
		}
		if strings.HasPrefix(got, "-") {
			t.Errorf("AcceptLanguageFromLocale(%q) = %q, which Chrome would read as another flag", in, got)
		}
	}
}

func TestTheConfiguredLanguageWinsOverTheLocale(t *testing.T) {
	for _, tc := range []struct{ language, lang, want string }{
		{"de-DE", "ru_RU.UTF-8", "de-DE"},
		{"", "ru_RU.UTF-8", "ru-RU"},
		{"", "C", ""},
		{"", "", ""},
		// Refused by the settings page, but init.yaml may contain anything.
		{"german language", "ru_RU.UTF-8", "ru-RU"},
	} {
		t.Setenv("LANG", tc.lang)
		if got := (Config{Language: tc.language}).LanguageTag(); got != tc.want {
			t.Errorf("language %q with LANG=%q is %q, want %q", tc.language, tc.lang, got, tc.want)
		}
	}
}

// Without these a page sees the clock of the system, and Intl its language,
// whatever the flags and preferences of the browser say.
func TestTheEnvironmentCarriesTheTimezoneAndTheLanguage(t *testing.T) {
	t.Setenv("TZ", "UTC")
	t.Setenv("LANGUAGE", "en")

	env := (Config{Timezone: "Asia/Tokyo", Language: "ja-JP"}).Environ()
	for _, want := range []string{"TZ=Asia/Tokyo", "LANGUAGE=ja_JP"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s is missing", want)
		}
	}
	env = (Config{}).Environ()
	for _, want := range []string{"TZ=UTC", "LANGUAGE=en"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s of the system is gone", want)
		}
	}
}

// Every backend, and both the command line and the CDP override, must go
// through Config.LanguageTag. The CDP one is the easier to forget and the more
// damaging: `acceptLanguage` on setUserAgentOverride is also what
// `navigator.language` and `navigator.languages` report to the page, so a raw
// locale there is readable by the challenge in one line of JavaScript.
func TestNoBackendPassesTheRawLocaleToTheBrowser(t *testing.T) {
	for _, path := range []string{
		"webdriver/browser.go",
		"chromedp/browser.go",
		"geckodriver/browser.go",
	} {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, line := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if strings.Contains(line, `os.Getenv("LANG")`) {
				t.Errorf("%s reads $LANG itself: %s", path, strings.TrimSpace(line))
			}
		}
	}
}
