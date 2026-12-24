package browser

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// countriesTable has lines of `<country> <time zone> <language>`: from tzdata,
// for a country with several zones the one most people live in, and from CLDR.
//
//go:embed countries.txt
var countriesTable string

const (
	// traceURL is Cloudflare's own answer to "where am I", which every site
	// behind it has. No other service learns the address.
	traceURL     = "https://www.cloudflare.com/cdn-cgi/trace"
	traceTimeout = 10 * time.Second

	// Some proxies change their address from time to time.
	rememberCountry = 10 * time.Minute
	rememberFailure = time.Minute
)

// Country is the time zone and the language that fit the address a browser's
// traffic comes from. A site knows the country of the address, and a browser
// there with the clock of another continent stands out.
type Country struct {
	Code     string
	Timezone string
	Language string
}

// findCountry returns nil for the codes that name no country, like T1 for Tor.
func findCountry(code string) *Country {
	for line := range strings.Lines(countriesTable) {
		fields := strings.Fields(line)
		if len(fields) == 3 && strings.EqualFold(fields[0], code) {
			return &Country{Code: fields[0], Timezone: fields[1], Language: fields[2]}
		}
	}
	return nil
}

type knownCountry struct {
	until   time.Time
	country *Country
}

// Countries remembers the countries that proxies come out in, and the one of
// this machine. The zero value is ready to use.
type Countries struct {
	mu    sync.Mutex
	known map[Proxy]knownCountry
	// url replaces traceURL in tests.
	url string
}

// Of returns nil if nobody can tell. That is no reason not to start a browser.
func (c *Countries) Of(ctx context.Context, proxy *Proxy, logger Logger) *Country {
	key := proxy.Key()
	c.mu.Lock()
	known, ok := c.known[key]
	c.mu.Unlock()
	if ok && time.Now().Before(known.until) {
		return known.country
	}

	country, err := askCountry(ctx, FirstNonEmpty(c.url, traceURL), proxy)
	if ctx.Err() != nil {
		// The caller has gone, which says nothing about the proxy.
		return nil
	}
	if err != nil {
		logger.Warn("could not find out the country of the browser's address", "err", err)
	} else {
		logger.Debug("the country of the browser's address", "country", country)
	}

	now := time.Now()
	remember := rememberCountry
	if country == nil {
		remember = rememberFailure
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known == nil {
		c.known = map[Proxy]knownCountry{}
	}
	for key, known := range c.known {
		if !now.Before(known.until) {
			delete(c.known, key)
		}
	}
	c.known[key] = knownCountry{until: now.Add(remember), country: country}
	return country
}

func askCountry(ctx context.Context, url string, proxy *Proxy) (*Country, error) {
	ctx, cancel := context.WithTimeout(ctx, traceTimeout)
	defer cancel()

	transport, err := HTTPTransport(proxy)
	if err != nil {
		return nil, err
	}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", request.URL.Host, response.Status)
	}
	answer, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(answer)) {
		if code, ok := strings.CutPrefix(line, "loc="); ok {
			return findCountry(strings.TrimSpace(code)), nil
		}
	}
	return nil, errors.New("the answer names no country")
}
