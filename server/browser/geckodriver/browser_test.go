package geckodriverbackend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/trinity-aml/flaresolverr-go/server/browser/w3c"
)

// WebRTC goes over UDP, past the proxy: without the preference any page can
// learn the real IP by asking a STUN server.
func TestWebRTCStaysBehindTheProxy(t *testing.T) {
	const pref = "media.peerconnection.ice.proxy_only"

	proxied := &geckoBrowser{proxy: &Proxy{URL: "http://proxy.test:3128"}}
	if got := proxied.firefoxPrefs()[pref]; got != true {
		t.Errorf("%s is %v for a proxied browser, want true", pref, got)
	}
	// Without a proxy there is no address to hide, so nothing is changed.
	if got, set := (&geckoBrowser{}).firefoxPrefs()[pref]; set {
		t.Errorf("%s is %v for a browser without a proxy, want it unset", pref, got)
	}
}

// $LANG is a locale and not a language tag: passed through as it is, pages read
// navigator.language as "en-US.UTF-8", which no browser reports.
func TestTheLanguageIsATagAndNotALocale(t *testing.T) {
	const pref = "intl.accept_languages"

	t.Setenv("LANG", "ru_RU.UTF-8")
	if got := (&geckoBrowser{}).firefoxPrefs()[pref]; got != "ru-RU" {
		t.Errorf("%s is %v, want ru-RU", pref, got)
	}
	// It names no language, so Firefox keeps its own.
	t.Setenv("LANG", "C.UTF-8")
	if got, set := (&geckoBrowser{}).firefoxPrefs()[pref]; set {
		t.Errorf("%s is %v, want it unset", pref, got)
	}
}

// Every page used to be reported as 200, whatever the site had answered.
func TestTheStatusIsReadFromThePage(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"404", 404},
		// The browser does not tell, and the pipeline keeps its 200.
		{"0", 0},
	} {
		driver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), "responseStatus") {
				t.Errorf("unexpected command %s %s", r.URL.Path, body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":`+tc.value+`}`)
		}))
		b := &geckoBrowser{sess: &w3c.Session{HTTP: driver.Client(), BaseURL: driver.URL, ID: "1"}}
		got, err := b.DocumentResponse(context.Background(), "http://site.test/")
		driver.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != tc.want || got.URL != "http://site.test/" {
			t.Errorf("got %+v, want status %d", got, tc.want)
		}
	}
}
