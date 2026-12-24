package flaresolverr

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	neturl "net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// protectedSite lets nobody in without the cookie, except to /open, and then
// tells what it was sent.
func protectedSite(t *testing.T) string {
	t.Helper()
	orDash := func(value string) string {
		if value == "" {
			return "-"
		}
		return value
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookies := r.Header.Get("Cookie")
		if r.URL.Path != "/open" && !strings.Contains(cookies, "cf_clearance=ok") {
			w.Header().Set("cf-mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Just a moment...")
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Location", "/next")
		w.Header().Set("Alt-Svc", `h3=":443"`)
		w.WriteHeader(http.StatusFound)
		_, _ = fmt.Fprintf(w, "%s %s ua=%s cookies=%s hints=%s own=%s%s body=%s", r.Method, r.RequestURI,
			orDash(r.Header.Get("User-Agent")), orDash(cookies), orDash(r.Header.Get("Sec-Ch-Ua")),
			orDash(r.Header.Get("X-Hostname")), orDash(r.Header.Get("X-Hop")), body)
	}))
	t.Cleanup(site.Close)
	return site.URL
}

// newForwardingServer has browsers that bring back a cookie of this value.
func newForwardingServer(t *testing.T, value string) (*Server, *fakeFactory) {
	t.Helper()
	factory := &fakeFactory{
		cookies:   []Cookie{{Name: "cf_clearance", Value: value}},
		solveTime: 50 * time.Millisecond,
	}
	server := newTestServer(t)
	server.service = newService(Config{LogLevel: "error"}, factory)
	t.Cleanup(func() { _ = server.service.Close() })
	return server, factory
}

func forwardTo(t *testing.T, server *Server, method, path, body string, headers map[string]string) (int, http.Header, string) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder.Code, recorder.Header(), recorder.Body.String()
}

func TestASiteWithoutAChallengeCostsNoBrowser(t *testing.T) {
	site := protectedSite(t)
	server, factory := newForwardingServer(t, "ok")
	status, header, body := forwardTo(t, server, "GET", "/open?q=%2F1", "", map[string]string{
		"X-Hostname": site,
		"User-Agent": "curl/8",
		"Sec-Ch-Ua":  "own",
		"Connection": "x-hop",
		"X-Hop":      "1",
		"Cookie":     "a=1",
	})
	// The client follows redirects, or does not.
	if status != http.StatusFound || header.Get("Location") != "/next" || header.Get("Alt-Svc") != "" {
		t.Errorf("got %d %v", status, header)
	}
	if want := "GET /open?q=%2F1 ua=curl/8 cookies=a=1 hints=own own=-- body="; body != want {
		t.Errorf("got  %q\nwant %q", body, want)
	}
	// Nothing is added for a client that does not say what it is.
	if _, _, body := forwardTo(t, server, "GET", "/open", "", map[string]string{"X-Hostname": site}); !strings.Contains(body, " ua=- ") {
		t.Errorf("a user agent of our own: %q", body)
	}
	if got := len(factory.all()); got != 0 {
		t.Errorf("%d browsers", got)
	}
}

func TestAChallengeIsSolvedOnceForEverybody(t *testing.T) {
	site := protectedSite(t)
	server, factory := newForwardingServer(t, "ok")
	headers := map[string]string{
		"X-Hostname": site,
		"User-Agent": "curl/8",
		"Sec-Ch-Ua":  "own",
		"Cookie":     "a=1; cf_clearance=old",
	}
	check := func() {
		_, _, body := forwardTo(t, server, "POST", "/v1", "x=1", headers)
		if want := "POST /v1 ua=fake-ua cookies=a=1; cf_clearance=ok hints=- own=-- body=x=1"; body != want {
			t.Errorf("got  %q\nwant %q", body, want)
		}
	}
	var together sync.WaitGroup
	for range 3 {
		together.Go(check)
	}
	together.Wait()
	check()
	if got := len(factory.all()); got != 1 {
		t.Fatalf("%d browsers, want 1", got)
	}
	visited := factory.all()[0].request(t)
	if visited.URL != site+"/v1" || visited.Method != "GET" || !visited.ReturnOnlyCookies {
		t.Errorf("the browser went to %+v", visited)
	}

	headers["X-Bypass-Cache"] = "true"
	check()
	if got := len(factory.all()); got != 2 {
		t.Errorf("%d browsers, want a new one", got)
	}
}

func TestAnAnswerThatStaysAChallengeIsPassedOn(t *testing.T) {
	site := protectedSite(t)
	server, factory := newForwardingServer(t, "bad")
	for browsers := 1; browsers < 3; browsers++ {
		status, _, _ := forwardTo(t, server, "GET", "/", "", map[string]string{"X-Hostname": site})
		if status != http.StatusForbidden {
			t.Errorf("status %d", status)
		}
		// A cookie that no longer works is replaced.
		if got := len(factory.all()); got != browsers {
			t.Errorf("%d browsers, want %d", got, browsers)
		}
	}
}

func TestTheProxyOfTheHeaderIsUsedForEverything(t *testing.T) {
	// As a proxy it answers for every host.
	site := protectedSite(t)
	server, factory := newForwardingServer(t, "ok")
	_, _, body := forwardTo(t, server, "GET", "/page", "", map[string]string{
		"X-Hostname": "http://a.test:81",
		"X-Proxy":    strings.Replace(site, "http://", "http://user:p%40ss@", 1),
	})
	if !strings.HasPrefix(body, "GET http://a.test:81/page ") {
		t.Errorf("got %q", body)
	}
	if want := (Proxy{URL: site, Username: "user", Password: "p@ss"}); len(factory.proxies) != 1 || *factory.proxies[0] != want {
		t.Errorf("the browsers got %+v, want %+v", factory.proxies, want)
	}
	status, _, _ := forwardTo(t, server, "GET", "/", "", map[string]string{"X-Hostname": "a.test", "X-Proxy": "ftp://p:1"})
	if status != http.StatusBadRequest {
		t.Errorf("an unusable proxy gives %d, want 400", status)
	}
	// Nobody is there, and nobody else may be asked.
	status, _, _ = forwardTo(t, server, "GET", "/open", "", map[string]string{"X-Hostname": site, "X-Proxy": "http://127.0.0.1:1"})
	if status != http.StatusBadGateway {
		t.Errorf("a dead proxy gives %d, want 502", status)
	}
}

// A provider may give its customer another public address for each address of the
// site, and the cookies count for only one of them.
func TestTheCookiesGoWhereTheyAreAccepted(t *testing.T) {
	visits := map[string]int{}
	var mu sync.Mutex
	site := func(name string, accepts bool) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			visits[name]++
			mu.Unlock()
			if !accepts || !strings.Contains(r.Header.Get("Cookie"), "cf_clearance=ok") {
				w.Header().Set("Cf-Mitigated", "challenge")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			body, _ := io.ReadAll(r.Body)
			_, _ = fmt.Fprintf(w, "%s got %s", name, body)
		})
	}
	one := httptest.NewServer(site("one", false))
	defer one.Close()
	_, port, err := net.SplitHostPort(one.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.2:"+port)
	if err != nil {
		t.Skipf("no second address here: %v", err)
	}
	two := &http.Server{Handler: site("two", true)}
	go func() { _ = two.Serve(listener) }()
	defer two.Close()

	server, factory := newForwardingServer(t, "ok")
	server.service.clients.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "localhost" {
			t.Errorf("looked up %q", host)
		}
		return []netip.Addr{
			netip.MustParseAddr("::ffff:127.0.0.1"),
			// Nobody is there.
			netip.MustParseAddr("127.0.0.3"),
			netip.MustParseAddr("127.0.0.2"),
		}, nil
	}
	for range 2 {
		status, _, body := forwardTo(t, server, "POST", "/", "x=1", map[string]string{"X-Hostname": "http://localhost:" + port})
		if status != http.StatusOK || body != "two got x=1" {
			t.Errorf("got %d %q", status, body)
		}
	}
	if got := len(factory.all()); got != 1 {
		t.Errorf("%d browsers, want 1", got)
	}
	// Without cookies, with them, and once more instead of the dead address. The
	// second request went straight to the right one.
	if visits["one"] != 3 || visits["two"] != 2 {
		t.Errorf("visits %v", visits)
	}
}

// Files must arrive as they are: compressed if they were, with the length the
// site gave, piece by piece, and never silently cut short.
func TestTheBodyIsPassedOnAsItComes(t *testing.T) {
	more := make(chan struct{})
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			packer := gzip.NewWriter(w)
			_, _ = io.WriteString(packer, r.Header.Get("Accept-Encoding"))
			_ = packer.Close()
		case "/slow":
			w.Header()["Content-Type"] = nil
			_, _ = io.WriteString(w, "<html>first ")
			_ = http.NewResponseController(w).Flush()
			<-more
			_, _ = io.WriteString(w, "second")
		case "/broken":
			_, _ = io.WriteString(w, "part")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case "/length":
			w.Header().Set("Content-Length", "1000000")
		}
	}))
	defer site.Close()
	service, _ := newForwardingServer(t, "ok")
	server := httptest.NewServer(service.Handler())
	defer server.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	get := func(method, path string, headers map[string]string) *http.Response {
		request, err := http.NewRequest(method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Hostname", site.URL)
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}

	response := get("GET", "/gzip", map[string]string{"Accept-Encoding": "gzip, br"})
	unpacked, err := gzip.NewReader(response.Body)
	if err != nil {
		t.Fatalf("not packed any more: %v", err)
	}
	if text, _ := io.ReadAll(unpacked); string(text) != "gzip, br" || response.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("got %q %v", text, response.Header)
	}

	response = get("GET", "/slow", nil)
	first := make([]byte, 12)
	if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != "<html>first " {
		t.Errorf("got %q, %v before the end", first, err)
	}
	close(more)
	if rest, err := io.ReadAll(response.Body); err != nil || string(rest) != "second" {
		t.Errorf("got %q, %v", rest, err)
	}
	if got, set := response.Header["Content-Type"]; set {
		t.Errorf("a type the site did not give: %q", got)
	}

	if text, err := io.ReadAll(get("GET", "/broken", nil).Body); err == nil {
		t.Errorf("half an answer passed for a whole one: %q", text)
	}
	if got := get("HEAD", "/length", nil).ContentLength; got != 1000000 {
		t.Errorf("length %d", got)
	}
}

// stuckSite sends the beginning of an answer and then nothing.
type stuckSite struct{}

func (stuckSite) RoundTrip(r *http.Request) (*http.Response, error) {
	reader, writer := io.Pipe()
	context.AfterFunc(r.Context(), func() { _ = writer.CloseWithError(r.Context().Err()) })
	go func() { _, _ = io.WriteString(writer, "part") }()
	return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
}

func TestASiteThatStopsSendingIsGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		call := &forwardCall{method: "GET", header: http.Header{}}
		response, err := call.send(t.Context(), stuckSite{}, &neturl.URL{Scheme: "https", Host: "a.test"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		// A client that takes its time is no reason to give up.
		time.Sleep(10 * forwardIdleTimeout)
		started := time.Now()
		part, err := io.ReadAll(response.Body)
		if string(part) != "part" || err != errForwardIdle || time.Since(started) != forwardIdleTimeout {
			t.Errorf("got %q, %v after %v", part, err, time.Since(started))
		}
	})
}

func TestRefusals(t *testing.T) {
	html := "text/html; charset=UTF-8"
	for _, tc := range []struct {
		status                           int
		server, contentType, extra, name string
		want                             refusal
	}{
		{403, "cloudflare", html, "Cf-Mitigated: challenge", "challenge", refusedByChallenge},
		{503, "cloudflare", html, "Cf-Mitigated: challenge", "challenge with another status", refusedByChallenge},
		{403, "cloudflare", html, "", "block", refusedByBlock},
		{403, "ddos-guard", html, "", "DDoS-Guard", refusedByChallenge},
		// These come from the site.
		{403, "cloudflare", html, "Cf-Cache-Status: DYNAMIC", "passed the cache", notRefused},
		{403, "cloudflare", "application/json", "", "no page", notRefused},
		{403, "nginx", html, "", "no protection", notRefused},
		{200, "cloudflare", html, "", "a page", notRefused},
		{200, "ddos-guard", html, "", "a page behind DDoS-Guard", notRefused},
	} {
		header := http.Header{"Server": {tc.server}, "Content-Type": {tc.contentType}}
		if name, value, found := strings.Cut(tc.extra, ": "); found {
			header.Set(name, value)
		}
		if got := refusalOf(tc.status, header); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestForwardAddresses(t *testing.T) {
	for _, tc := range []struct{ host, uri, want string }{
		{"a.test", "/x?y=1", "https://a.test/x?y=1"},
		{"http://a.test:81", "/", "http://a.test:81/"},
		{"пример.рф", "/", "https://xn--e1afmkfd.xn--p1ai/"},
		{"[::1]:8443", "/a%2Fb?", "https://[::1]:8443/a%2Fb?"},
		// The path cannot name another host.
		{"a.test", "//b.test/x", "https://a.test//b.test/x"},
		{"", "/", ""},
		{"ftp://a.test", "/", ""},
		{"a.test/path", "/", ""},
		{"u:p@a.test", "/", ""},
		{"a.test?x", "/", ""},
		{"a b", "/", ""},
	} {
		uri, err := neturl.ParseRequestURI(tc.uri)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if url, err := forwardAddress(tc.host, uri); err == nil {
			got = url.String()
		}
		if got != tc.want {
			t.Errorf("%q with %q is %q, want %q", tc.host, tc.uri, got, tc.want)
		}
	}
}
