package flaresolverr

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func solved(url string, cookies ...Cookie) *ChallengeResolutionResult {
	return &ChallengeResolutionResult{URL: url, UserAgent: "UA/1", Cookies: cookies}
}

func cookieNames(known *clearance) string {
	if known == nil {
		return ""
	}
	var names []string
	for _, cookie := range known.cookies {
		names = append(names, cookie.Name)
	}
	return strings.Join(names, " ")
}

func TestOnlyTheCookiesOfTheProtectionAreKept(t *testing.T) {
	cache := newClearanceCache()
	url := "https://www.site.test/page"
	cache.store("https://site.test/", nil, solved(url,
		Cookie{Name: "cf_clearance", Domain: ".site.test"},
		Cookie{Name: "__cf_bm", Domain: ".Site.test"},
		Cookie{Name: "login", Domain: ".site.test"},
		Cookie{Name: "cf_clearance", Domain: "notsite.test"},
	))
	for url, want := range map[string]string{
		url:                       "cf_clearance __cf_bm",
		"https://site.test/other": "cf_clearance __cf_bm",
		"https://SITE.test:8443/": "cf_clearance __cf_bm",
		"https://notsite.test/":   "",
		"https://api.site.test/":  "",
	} {
		if got := cookieNames(cache.get(url, nil)); got != want {
			t.Errorf("%s has %q, want %q", url, got, want)
		}
	}

	// A browser reports the xn-- form of such a name.
	cache.store("https://пример.рф/", nil, solved("https://xn--e1afmkfd.xn--p1ai/",
		Cookie{Name: "cf_clearance", Domain: ".xn--e1afmkfd.xn--p1ai"}))
	if cache.get("https://пример.рф/x", nil) == nil {
		t.Error("nothing is known for a name in another script")
	}
}

func TestAClearanceBelongsToOneAddress(t *testing.T) {
	cache := newClearanceCache()
	url := "https://site.test/"
	one, two := &Proxy{URL: "http://one:1"}, &Proxy{URL: "http://two:1"}
	cache.store(url, one, solved(url, Cookie{Name: "__ddg2_"}))
	if got := cookieNames(cache.get(url, &Proxy{URL: "http://one:1"})); got != "__ddg2_" {
		t.Errorf("got %q", got)
	}
	if cache.get(url, two) != nil || cache.get(url, nil) != nil {
		t.Error("another address must not get it")
	}
	cache.forget(url, one)
	if cache.get(url, one) != nil {
		t.Error("it was not forgotten")
	}

	// Two ways to say "no proxy".
	cache.store(url, nil, solved(url, Cookie{Name: "__ddg2_"}))
	if cache.get(url, &Proxy{}) == nil {
		t.Error("an empty proxy is no proxy")
	}
}

func TestWithoutAProofThereIsNothingToKeep(t *testing.T) {
	cache := newClearanceCache()
	url := "https://site.test/"
	cache.store(url, nil, solved(url, Cookie{Name: "__cf_bm"}))
	if got := cache.get(url, nil); got != nil {
		t.Errorf("got %+v", got)
	}
}

func TestAClearanceGetsTooOld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newClearanceCache()
		url := "https://site.test/"
		cache.store(url, nil, solved(url, Cookie{Name: "cf_clearance"}))
		time.Sleep(clearanceMaxAge - time.Second)
		if cache.get(url, nil) == nil {
			t.Error("too early")
		}
		time.Sleep(time.Second)
		if cache.get(url, nil) != nil {
			t.Error("too late")
		}
	})
}

func TestTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newClearanceCache()
		url := "https://site.test/"
		end, err := cache.turn(t.Context(), url, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Another host has nothing to wait for.
		other, err := cache.turn(t.Context(), "https://other.test/", nil)
		if err != nil {
			t.Fatal(err)
		}
		other()

		var order []string
		go func() {
			end, err := cache.turn(t.Context(), url, nil)
			if err != nil {
				t.Error(err)
				return
			}
			order = append(order, "second")
			end()
		}()
		impatient, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := cache.turn(impatient, url, nil); err == nil {
			t.Error("two at a time")
		}
		order = append(order, "first")
		end()
		synctest.Wait()
		if !slices.Equal(order, []string{"first", "second"}) {
			t.Errorf("order %v", order)
		}
		if len(cache.turns) != 0 {
			t.Errorf("%d turns left behind", len(cache.turns))
		}
	})
}
