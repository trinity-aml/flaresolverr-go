package browser

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// ProvesClearance tells whether a cookie of this name proves a solved challenge.
// Cloudflare's others come without one.
func ProvesClearance(name string) bool {
	return name == "cf_clearance" || strings.HasPrefix(name, "__ddg")
}

// ErrNoPageAfterChallenge ends the solving of a challenge that has passed and
// yet stays on screen.
var ErrNoPageAfterChallenge = errors.New("the challenge has passed, but no page has come after it")

// clearanceSettles is how long a new cookie and the challenge must be there
// together. Between passing and the next page there is always a moment with both.
const clearanceSettles = 5 * time.Second

// ClearanceWatch notices that a challenge has passed by the cookie it brings.
//
// Behind a challenge may be a file. Then the browser saves that and goes on
// showing the challenge, though it has passed. A caller who wants nothing but
// the cookies has them at that point; for everybody else there is no watch, and
// a nil one never reports anything.
type ClearanceWatch struct {
	page   Page
	url    string
	before []Cookie
	since  time.Time
}

func newClearanceWatch(ctx context.Context, p Page, rawURL string) *ClearanceWatch {
	w := &ClearanceWatch{page: p, url: rawURL}
	w.before = w.clearance(ctx)
	return w
}

func (w *ClearanceWatch) clearance(ctx context.Context) []Cookie {
	cookies, err := w.page.PageCookies(ctx, w.url)
	if err != nil {
		w.page.PageLogger().Debug("reading the cookies during a challenge failed", "err", err)
	}
	return slices.DeleteFunc(slices.Clone(cookies), func(cookie Cookie) bool {
		return !ProvesClearance(cookie.Name)
	})
}

// got tells whether there is a clearance now that was not there before. The one
// from before proves nothing: the site has just refused it.
func (w *ClearanceWatch) got(ctx context.Context) bool {
	if w == nil {
		return false
	}
	return slices.ContainsFunc(w.clearance(ctx), func(now Cookie) bool {
		return !slices.ContainsFunc(w.before, func(old Cookie) bool {
			return old.Name == now.Name && old.Value == now.Value
		})
	})
}

// Settled is for the loop of a solver: once it is true, waiting for another page
// is pointless.
func (w *ClearanceWatch) Settled(ctx context.Context) bool {
	switch {
	case !w.got(ctx):
		if w != nil {
			w.since = time.Time{}
		}
		return false
	case w.since.IsZero():
		w.since = time.Now()
	}
	return time.Since(w.since) >= clearanceSettles
}
