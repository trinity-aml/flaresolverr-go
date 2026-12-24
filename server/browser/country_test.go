package browser

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEveryLineOfTheCountriesIsComplete(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(countriesTable), "\n")
	for _, line := range lines {
		fields := strings.Split(line, " ")
		if len(fields) != 3 || len(fields[0]) != 2 || !strings.Contains(fields[1], "/") ||
			AcceptLanguageFromLocale(fields[2]) != fields[2] {
			t.Errorf("line %q", line)
		}
	}
	if len(lines) <= 240 {
		t.Errorf("only %d countries", len(lines))
	}
}

func TestCountries(t *testing.T) {
	for code, want := range map[string]string{
		"DE": "Europe/Berlin de-DE",
		"ru": "Europe/Moscow ru-RU",
		"US": "America/New_York en-US",
		// Tor, and nothing at all.
		"T1": "",
		"":   "",
	} {
		got := ""
		if country := findCountry(code); country != nil {
			got = country.Timezone + " " + country.Language
		}
		if got != want {
			t.Errorf("%q is %q, want %q", code, got, want)
		}
	}
}

func TestTheCountryIsAskedForThroughTheProxyAndOnlyOnce(t *testing.T) {
	var requests []string
	answer := "fl=1\nip=192.0.2.1\nloc=JP\ntls=off\n"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.RequestURI+" "+r.Header.Get("Proxy-Authorization"))
		_, _ = io.WriteString(w, answer)
	}))
	defer proxy.Close()

	countries := &Countries{url: "http://trace.test/"}
	of := func(proxy *Proxy) *Country { return countries.Of(context.Background(), proxy, discardLogger{}) }
	own := &Proxy{URL: proxy.URL, Username: "user", Password: "pa:ss"}
	for range 2 {
		if got := of(own); got == nil || got.Timezone != "Asia/Tokyo" {
			t.Fatalf("got %+v", got)
		}
	}
	// user:pa:ss
	if want := "http://trace.test/ Basic dXNlcjpwYTpzcw=="; len(requests) != 1 || requests[0] != want {
		t.Errorf("the proxy got %q, want only %q", requests, want)
	}

	// Another proxy may come out elsewhere, or not tell.
	answer = "<html>blocked</html>"
	for range 2 {
		if got := of(&Proxy{URL: proxy.URL}); got != nil {
			t.Errorf("got %+v from an answer without a country", got)
		}
	}
	if len(requests) != 2 {
		t.Errorf("a failure is asked for again at once: %q", requests)
	}
}

// A client that hangs up must not make the next one think that nobody knows.
func TestACancelledQuestionIsNotAnAnswer(t *testing.T) {
	countries := &Countries{url: "http://trace.test/"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := countries.Of(ctx, &Proxy{URL: "http://127.0.0.1:1"}, discardLogger{}); got != nil {
		t.Errorf("got %+v", got)
	}
	if len(countries.known) != 0 {
		t.Errorf("remembered %+v", countries.known)
	}
}
