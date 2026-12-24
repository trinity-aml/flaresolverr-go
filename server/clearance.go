package flaresolverr

import (
	"context"
	"net/netip"
	neturl "net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
)

// clearanceMaxAge is what Cloudflare lets a solved challenge count for, unless
// the site changes it. The date in the cookie itself is a year away and means
// nothing.
const clearanceMaxAge = 30 * time.Minute

// protectionCookies are those of Cloudflare and DDoS-Guard. Those of the site
// stay out: they may be somebody's login, and the cache is for everybody.
var protectionCookies = []string{"cf_", "__cf", "__ddg"}

// clearance is the cookies that prove a solved challenge. They are bound to the
// user agent, and to the address that they were given to.
type clearance struct {
	userAgent string
	cookies   []Cookie
	// address is where the site accepted them from a program of ours, see
	// Service.forward. Unset if that is not known.
	address atomic.Pointer[netip.Addr]
}

func (c *clearance) acceptedAt() netip.Addr {
	if c != nil {
		if address := c.address.Load(); address != nil {
			return *address
		}
	}
	return netip.Addr{}
}

// acceptAt makes later requests go to the same address of the site.
func (c *clearance) acceptAt(address netip.Addr) {
	if c != nil && address.IsValid() {
		c.address.Store(&address)
	}
}

func (c *clearance) has(name string) bool {
	return slices.ContainsFunc(c.cookies, func(cookie Cookie) bool { return cookie.Name == name })
}

// clearanceFrom takes the part of a solution that is of use on host, or nil if
// it proves nothing there.
func clearanceFrom(solution *ChallengeResolutionResult, host string) *clearance {
	found := &clearance{userAgent: solution.UserAgent}
	proven := false
	for _, cookie := range solution.Cookies {
		isOurs := slices.ContainsFunc(protectionCookies, func(start string) bool {
			return strings.HasPrefix(cookie.Name, start)
		})
		domain := strings.ToLower(strings.TrimPrefix(cookie.Domain, "."))
		fits := domain == "" || host == domain || strings.HasSuffix(host, "."+domain)
		if isOurs && fits {
			found.cookies = append(found.cookies, cookie)
			proven = proven || browserpkg.ProvesClearance(cookie.Name)
		}
	}
	if !proven {
		return nil
	}
	return found
}

// clearanceKey is a host, seen from an address.
type clearanceKey struct {
	host  string
	proxy Proxy
}

func newClearanceKey(rawURL string, proxy *Proxy) (clearanceKey, bool) {
	parsed, err := neturl.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return clearanceKey{}, false
	}
	return clearanceKey{host: browserpkg.HostName(parsed), proxy: proxy.Key()}, true
}

type storedClearance struct {
	at        time.Time
	clearance *clearance
}

// clearanceCache keeps the cookies of solved challenges for later requests.
type clearanceCache struct {
	mu    sync.Mutex
	known map[clearanceKey]storedClearance
	// turns has a channel for every host whose challenge is being solved. It is
	// closed at the end of that.
	turns map[clearanceKey]chan struct{}
}

func newClearanceCache() *clearanceCache {
	return &clearanceCache{
		known: map[clearanceKey]storedClearance{},
		turns: map[clearanceKey]chan struct{}{},
	}
}

// get returns nil if nothing is known that still counts.
func (c *clearanceCache) get(rawURL string, proxy *Proxy) *clearance {
	key, ok := newClearanceKey(rawURL, proxy)
	if !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if stored, ok := c.known[key]; ok && time.Since(stored.at) < clearanceMaxAge {
		return stored.clearance
	}
	return nil
}

// store keeps what a browser brought back from rawURL, for that host and for the
// one it was led to.
func (c *clearanceCache) store(rawURL string, proxy *Proxy, solution *ChallengeResolutionResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, stored := range c.known {
		if time.Since(stored.at) >= clearanceMaxAge {
			delete(c.known, key)
		}
	}
	for _, visited := range []string{rawURL, solution.URL} {
		key, ok := newClearanceKey(visited, proxy)
		if !ok {
			continue
		}
		if found := clearanceFrom(solution, key.host); found != nil {
			c.known[key] = storedClearance{at: time.Now(), clearance: found}
		}
	}
}

func (c *clearanceCache) forget(rawURL string, proxy *Proxy) {
	if key, ok := newClearanceKey(rawURL, proxy); ok {
		c.mu.Lock()
		delete(c.known, key)
		c.mu.Unlock()
	}
}

func (c *clearanceCache) clear() {
	c.mu.Lock()
	clear(c.known)
	c.mu.Unlock()
}

// turn is for whoever is about to solve the challenge of a host: the others wait
// and then find the cookies here. The caller must call end.
func (c *clearanceCache) turn(ctx context.Context, rawURL string, proxy *Proxy) (end func(), err error) {
	key, _ := newClearanceKey(rawURL, proxy)
	for {
		c.mu.Lock()
		running, busy := c.turns[key]
		if !busy {
			done := make(chan struct{})
			c.turns[key] = done
			c.mu.Unlock()
			return func() {
				c.mu.Lock()
				delete(c.turns, key)
				c.mu.Unlock()
				close(done)
			}, nil
		}
		c.mu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
