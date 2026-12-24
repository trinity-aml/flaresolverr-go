package browser

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Solving a Turnstile widget without the page it belongs to.
//
// A widget checks the name of the host it runs on and nothing else of the page.
// So we open some address of that host and replace the document by one with just
// the widget.

const (
	turnstileAPI = "https://challenges.cloudflare.com/turnstile/v0/api.js"

	// quietPath is, on a site behind Cloudflare, plain text from Cloudflare
	// itself, without a challenge and without a content policy.
	quietPath = "/cdn-cgi/trace"

	widgetStateScript = "window.widgetState || null"

	// noWidgetScript is what widget.js reports if a content policy forbids the
	// script of the widget.
	noWidgetScript = "no script"

	widgetPoll = 200 * time.Millisecond
	// Most widgets want no click, and one before the widget has started is lost.
	widgetFirstClick = 2 * time.Second
	widgetClickEvery = 4 * time.Second
	// A widget repeats a failed challenge by itself.
	widgetMaxErrors = 3
)

var errNoWidgetScript = errors.New("the site does not let the widget load; is it on this very page?")

//go:embed widget.js
var showWidgetScript string

type widgetState struct {
	Token  string `json:"token"`
	Error  string `json:"error"`
	Errors int    `json:"errors"`
}

// failure says what is wrong if another attempt cannot help. The codes are listed at
// https://developers.cloudflare.com/turnstile/troubleshooting/client-side-errors/error-codes/
func (s widgetState) failure() string {
	switch s.Error {
	case "110100", "110110", "400020":
		return "no such sitekey"
	case "110200":
		return "the sitekey is not meant for this host"
	case "400070":
		return "the sitekey is disabled"
	}
	if s.Errors >= widgetMaxErrors {
		return "the challenge failed"
	}
	return ""
}

func showWidget(widget *Widget) (string, error) {
	options := map[string]string{"sitekey": widget.Sitekey}
	if widget.Action != "" {
		options["action"] = widget.Action
	}
	if widget.CData != "" {
		options["cData"] = widget.CData
	}
	encoded, err := json.Marshal(options)
	if err != nil {
		return "", err
	}
	// One pass over the script: the options come from outside and may contain
	// anything, also a placeholder.
	return strings.NewReplacer(
		"__OPTIONS__", string(encoded),
		"__API__", `"`+turnstileAPI+`"`,
	).Replace(showWidgetScript), nil
}

// widgetToken solves the widget. Only the caller's deadline ends the waiting for
// one that neither passes nor fails.
func widgetToken(ctx context.Context, p Page, rawURL string, widget *Widget) (string, error) {
	quiet, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	quiet = &url.URL{Scheme: quiet.Scheme, Host: quiet.Host, Path: quietPath}

	token, err := widgetTokenAt(ctx, p, quiet.String(), widget)
	if !errors.Is(err, errNoWidgetScript) {
		return token, err
	}
	// Elsewhere the quiet path is an error page, and its policy may forbid
	// everything. The page that has the widget allows it.
	p.PageLogger().Debug("no widgets there; trying the page itself", "address", quiet.String())
	return widgetTokenAt(ctx, p, rawURL, widget)
}

func widgetTokenAt(ctx context.Context, p Page, address string, widget *Widget) (string, error) {
	if err := p.Navigate(ctx, Request{URL: address}); err != nil {
		return "", fmt.Errorf("navigate: %w", err)
	}
	script, err := showWidget(widget)
	if err != nil {
		return "", err
	}
	var host string
	if err := p.Evaluate(ctx, script, &host); err != nil {
		return "", fmt.Errorf("show the widget: %w", err)
	}
	wanted, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	if name := HostName(wanted); host != name {
		return "", fmt.Errorf("%s leads to %q instead, where its widgets do not work", name, host)
	}

	nextClick := time.Now().Add(widgetFirstClick)
	for {
		var state *widgetState
		if err := p.Evaluate(ctx, widgetStateScript, &state); err != nil {
			return "", fmt.Errorf("read the widget: %w", err)
		}
		if state == nil {
			return "", errors.New("the page of the widget is gone")
		}
		if state.Token != "" {
			return state.Token, nil
		}
		if state.Error == noWidgetScript {
			return "", errNoWidgetScript
		}
		if reason := state.failure(); reason != "" {
			return "", fmt.Errorf("turnstile error %s: %s", state.Error, reason)
		}
		if !time.Now().Before(nextClick) {
			if err := p.ClickWidget(ctx); err != nil {
				p.PageLogger().Debug("clicking the widget failed", "err", err)
			}
			nextClick = time.Now().Add(widgetClickEvery)
		}
		if err := SleepContext(ctx, widgetPoll); err != nil {
			return "", err
		}
	}
}
