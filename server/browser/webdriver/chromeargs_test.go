package webdriverbackend

import (
	"slices"
	"strings"
	"testing"
)

// WebRTC goes over UDP, which --proxy-server does not cover: without the policy
// any page can learn the real IP by asking a STUN server.
func TestWebRTCStaysBehindTheProxy(t *testing.T) {
	const policy = "--webrtc-ip-handling-policy=disable_non_proxied_udp"

	proxied := &webDriverBrowser{proxy: &Proxy{URL: "http://proxy.test:3128"}}
	if args := proxied.chromeArgs(); !slices.Contains(args, policy) {
		t.Errorf("a proxied browser starts without %s: %q", policy, args)
	}
	// Without a proxy there is no address to hide, so nothing is changed.
	for _, arg := range (&webDriverBrowser{}).chromeArgs() {
		if strings.Contains(arg, "webrtc") {
			t.Errorf("a browser without a proxy got %s", arg)
		}
	}
}
