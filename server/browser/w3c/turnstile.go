package w3c

import (
	"context"
	"fmt"
	"time"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
)

// ChallengeFrameSelector matches the cross-origin iframe Cloudflare serves the
// Turnstile widget from.
const ChallengeFrameSelector = `iframe[src*="challenges.cloudflare.com"]`

// ClickTurnstileCheckbox locates the "verify you are human" checkbox and clicks
// it natively. Returns whether the click was accepted, plus a diagnostic string.
//
// The path to that checkbox crosses two closed shadow roots — one hiding the
// challenges.cloudflare.com iframe in the host page, one hiding the checkbox
// inside that iframe's body — so none of it is visible to page JavaScript. An
// earlier version of this function ran document.querySelector from the page and
// consequently reported "no widget" on every single attempt: not a click that
// missed, a widget that could not be seen. The WebDriver element endpoints do
// see it, because the drivers hand over closed shadow roots (see ShadowRoot).
func (s *Session) ClickTurnstileCheckbox(ctx context.Context, logger browserpkg.Logger) (bool, string) {
	frame, walked, err := s.FindThroughShadowDOM(ctx, ChallengeFrameSelector)
	if err != nil {
		return false, fmt.Sprintf("locating the challenge frame failed after %d nodes: %v", walked, err)
	}
	if frame == "" {
		return false, fmt.Sprintf("no challenge frame on the page (%d nodes walked)", walked)
	}

	if err := s.SwitchToFrame(ctx, frame); err != nil {
		return false, "switch into the challenge frame: " + err.Error()
	}
	// Everything below addresses the iframe, including any later call on this
	// session — the pipeline reads Title and HTML right after us.
	defer func() {
		if err := s.SwitchToDefaultContent(ctx); err != nil {
			logger.Warn("could not return to the top-level browsing context", "err", err)
		}
	}()

	checkbox, walked, err := s.FindThroughShadowDOM(ctx, "input[type=checkbox]")
	if err != nil {
		return false, fmt.Sprintf("locating the checkbox failed after %d nodes: %v", walked, err)
	}
	if checkbox == "" {
		// A passive challenge has no checkbox at all; that is not a failure.
		return false, fmt.Sprintf("challenge frame has no checkbox (%d nodes walked)", walked)
	}

	// Another click would take the tick away again.
	if selected, err := s.ElementSelected(ctx, checkbox); err == nil && selected {
		return true, "already checked"
	}
	if err := s.ClickElement(ctx, checkbox); err != nil {
		return false, "click the checkbox: " + err.Error()
	}

	// Only report success once the widget agrees the click landed. Cloudflare
	// swaps the widget out on acceptance, so a stale reference is a pass, not a
	// failure.
	_ = browserpkg.SleepContext(ctx, 500*time.Millisecond)
	selected, err := s.ElementSelected(ctx, checkbox)
	if err != nil {
		return true, "clicked, widget replaced (" + err.Error() + ")"
	}
	return selected, fmt.Sprintf("clicked, checked=%t", selected)
}
