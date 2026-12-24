package flaresolverr

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func runCommand(t *testing.T, service *Service, command string) (V1Response, int) {
	t.Helper()
	var request V1Request
	if err := json.Unmarshal([]byte(command), &request); err != nil {
		t.Fatalf("%v in %s", err, command)
	}
	return service.ControllerV1(context.Background(), &request)
}

func TestTheCacheIsUsedOnlyWhenAskedFor(t *testing.T) {
	factory := &fakeFactory{cookies: []Cookie{{Name: "cf_clearance", Value: "solved"}, {Name: "login", Value: "me"}}}
	service := newService(Config{LogLevel: "error"}, factory)
	t.Cleanup(func() { _ = service.Close() })

	for _, tc := range []struct{ more, want string }{
		{``, ""},
		{``, ""},
		{`, "useCache": true, "cookies": [{"name": "a", "value": "1"}]`, "a=1 cf_clearance=solved"},
		{`, "useCache": true, "cookies": [{"name": "cf_clearance", "value": "own"}]`, "cf_clearance=own"},
		{`, "useCache": true, "proxy": {"url": "http://other:1"}`, ""},
	} {
		if res, status := runCommand(t, service, `{"cmd": "request.get", "url": "http://x.test/"`+tc.more+`}`); status != 200 {
			t.Fatalf("%s: %+v", tc.more, res)
		}
		browsers := factory.all()
		var sent []string
		for _, cookie := range browsers[len(browsers)-1].request(t).Cookies {
			sent = append(sent, cookie.Name+"="+cookie.Value)
		}
		if got := strings.Join(sent, " "); got != tc.want {
			t.Errorf("%s: sent %q, want %q", tc.more, got, tc.want)
		}
	}

	// For nothing but the cookies no browser is needed.
	const onlyCookies = `{"cmd": "request.get", "url": "http://x.test/", "useCache": true, "returnOnlyCookies": true}`
	before := len(factory.all())
	res, status := runCommand(t, service, onlyCookies)
	if status != 200 || res.Message != messageFromCache || res.Solution.UserAgent != "fake-ua" ||
		res.Solution.Status != 200 || len(res.Solution.Cookies) != 1 {
		t.Errorf("got %d %+v", status, res)
	}
	if got := len(factory.all()); got != before {
		t.Errorf("%d browsers for an answer from the cache", got-before)
	}

	service.ApplyConfig(Config{LogLevel: "error"})
	if res, _ := runCommand(t, service, onlyCookies); res.Message == messageFromCache {
		t.Error("new settings may mean another browser, so the cache must be empty")
	}
}

func TestASessionSolvesForItsOwnProxy(t *testing.T) {
	factory := &fakeFactory{cookies: []Cookie{{Name: "cf_clearance"}}}
	service := newService(Config{LogLevel: "error"}, factory)
	t.Cleanup(func() { _ = service.Close() })

	runCommand(t, service, `{"cmd": "sessions.create", "session": "s", "proxy": {"url": "http://a:1"}}`)
	runCommand(t, service, `{"cmd": "request.get", "session": "s", "url": "http://x.test/", "proxy": {"url": "http://b:1"}}`)
	known := func(proxy string) bool {
		return service.clearances.get("http://x.test/", &Proxy{URL: proxy}) != nil
	}
	if !known("http://a:1") || known("http://b:1") {
		t.Error("the cookies belong to the address the session's browser has")
	}
}

func TestAWidgetNeedsASitekey(t *testing.T) {
	factory := &fakeFactory{}
	service := newService(Config{LogLevel: "error"}, factory)
	t.Cleanup(func() { _ = service.Close() })

	res, status := runCommand(t, service, `{"cmd": "turnstile.solve", "url": "http://x.test/login"}`)
	if status != 500 || !strings.Contains(res.Message, "'sitekey'") || len(factory.all()) != 0 {
		t.Errorf("got %d %+v", status, res)
	}
	// The spelling of Turnstile's own options.
	_, status = runCommand(t, service, `{"cmd": "turnstile.solve", "url": "http://x.test/login", "siteKey": " 0x1 ", "cData": "c", "action": "a"}`)
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	widget := factory.all()[0].request(t).Widget
	if widget == nil || widget.Sitekey != "0x1" || widget.CData != "c" || widget.Action != "a" {
		t.Errorf("widget %+v", widget)
	}
}
