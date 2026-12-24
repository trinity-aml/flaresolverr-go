package flaresolverr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	neturl "net/url"
	"slices"
	"strings"
	"sync"
	"time"

	browserpkg "github.com/trinity-aml/flaresolverr-go/server/browser"
)

// Forwarding ordinary HTTP requests to a site behind a challenge.
//
// A request with the header x-hostname goes to that host as it is. If the site
// answers with a challenge, a browser solves it, and the request goes out again
// with the browser's cookies and user agent. The names of the headers are those
// of CloudflareBypassForScraping.
const (
	hostnameHeader    = "X-Hostname"
	proxyHeader       = "X-Proxy"
	bypassCacheHeader = "X-Bypass-Cache"

	// maxForwardedBodyBytes caps a request body, which has to be kept because it
	// may be sent twice.
	maxForwardedBodyBytes = 32 << 20

	// forwardIdleTimeout is between two pieces of an answer; a download may take
	// as long as it likes.
	forwardIdleTimeout = 90 * time.Second

	// maxForwardClients is how many transports to keep, one for each proxy and
	// each address of a site, for the sake of their open connections.
	maxForwardClients = 64

	// addressTimeout is for connecting to one address of a site that has others.
	addressTimeout = 5 * time.Second
)

// hopByHopHeaders concern one connection only, in both directions.
var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// isForwarded tells whether a request is meant for another site and not for us.
func isForwarded(r *http.Request) bool {
	return len(r.Header.Values(hostnameHeader)) > 0
}

// forwardTarget is where a request is to go.
type forwardTarget struct {
	url   *neturl.URL
	proxy *Proxy
	// fresh means not to use the cookies of an earlier challenge.
	fresh bool
}

func newForwardTarget(r *http.Request) (*forwardTarget, error) {
	if r.Method == http.MethodConnect {
		return nil, errors.New("CONNECT cannot be forwarded")
	}
	url, err := forwardAddress(r.Header.Get(hostnameHeader), r.URL)
	if err != nil {
		return nil, err
	}
	target := &forwardTarget{url: url}
	if raw := strings.TrimSpace(r.Header.Get(proxyHeader)); raw != "" {
		if target.proxy, err = browserpkg.ProxyFromURL(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", strings.ToLower(proxyHeader), err)
		}
	}
	target.fresh = parseBool(strings.TrimSpace(r.Header.Get(bypassCacheHeader)), false)
	return target, nil
}

// forwardAddress takes a host as in site.test, site.test:8443 or
// http://site.test; the rest is that of the request.
func forwardAddress(host string, requested *neturl.URL) (*neturl.URL, error) {
	host = strings.TrimSpace(host)
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	base, err := neturl.Parse(host)
	isBare := err == nil && (base.Scheme == "http" || base.Scheme == "https") &&
		base.Hostname() != "" && (base.Path == "" || base.Path == "/") &&
		base.User == nil && base.RawQuery == "" && !base.ForceQuery && base.Fragment == ""
	if !isBare {
		return nil, fmt.Errorf("%s must be a host name, with http:// in front if the site has no https",
			strings.ToLower(hostnameHeader))
	}
	name := browserpkg.HostName(base)
	if port := base.Port(); port != "" {
		name += ":" + port
	}
	return &neturl.URL{
		Scheme:     base.Scheme,
		Host:       name,
		Path:       requested.Path,
		RawPath:    requested.RawPath,
		RawQuery:   requested.RawQuery,
		ForceQuery: requested.ForceQuery,
	}, nil
}

// forwardCall is what is sent there, possibly twice.
type forwardCall struct {
	method string
	header http.Header
	body   []byte
}

func (c *forwardCall) headers(known *clearance) http.Header {
	header := endToEnd(c.header)
	for _, name := range []string{"Host", "Content-Length", "Expect", hostnameHeader, proxyHeader, bypassCacheHeader} {
		header.Del(name)
	}
	if known == nil {
		if _, ok := header["User-Agent"]; !ok {
			// Otherwise net/http adds one of its own.
			header["User-Agent"] = nil
		}
		return header
	}

	// The site compares the user agent with the one that got the cookies. The
	// hints of another browser would contradict it.
	for name := range header {
		if strings.HasPrefix(name, "Sec-Ch-Ua") {
			header.Del(name)
		}
	}
	header.Set("User-Agent", known.userAgent)

	var cookies []string
	for _, line := range header.Values("Cookie") {
		for pair := range strings.SplitSeq(line, ";") {
			pair = strings.TrimSpace(pair)
			if name, _, _ := strings.Cut(pair, "="); pair != "" && !known.has(name) {
				cookies = append(cookies, pair)
			}
		}
	}
	for _, cookie := range known.cookies {
		cookies = append(cookies, cookie.Name+"="+cookie.Value)
	}
	header.Set("Cookie", strings.Join(cookies, "; "))
	return header
}

// send does not follow redirects: that is up to the client.
func (c *forwardCall) send(ctx context.Context, transport http.RoundTripper, url *neturl.URL, known *clearance) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	idle := time.AfterFunc(forwardIdleTimeout, func() { cancel(errForwardIdle) })

	request, err := http.NewRequestWithContext(ctx, c.method, url.String(), bytes.NewReader(c.body))
	if err == nil {
		request.Header = c.headers(known)
		var response *http.Response
		if response, err = transport.RoundTrip(request); err == nil {
			idle.Stop()
			response.Body = &forwardBody{ReadCloser: response.Body, ctx: ctx, cancel: cancel, idle: idle}
			return response, nil
		}
	}
	idle.Stop()
	if context.Cause(ctx) == errForwardIdle {
		err = errForwardIdle
	}
	cancel(nil)
	return nil, fmt.Errorf("forward to %s: %w", url.Hostname(), err)
}

var errForwardIdle = fmt.Errorf("no data for %v", forwardIdleTimeout)

// forwardBody gives up on a site that has stopped sending. The time that the
// client takes to receive does not count.
type forwardBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   *time.Timer
}

func (b *forwardBody) Read(p []byte) (int, error) {
	b.idle.Reset(forwardIdleTimeout)
	n, err := b.ReadCloser.Read(p)
	b.idle.Stop()
	if err != nil && err != io.EOF && context.Cause(b.ctx) == errForwardIdle {
		err = errForwardIdle
	}
	return n, err
}

func (b *forwardBody) Close() error {
	b.idle.Stop()
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}

func endToEnd(header http.Header) http.Header {
	kept := header.Clone()
	for _, line := range header.Values("Connection") {
		for name := range strings.SplitSeq(line, ",") {
			kept.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range hopByHopHeaders {
		kept.Del(name)
	}
	return kept
}

// refusal is why the site did not get to see a request.
type refusal int

const (
	// notRefused is an answer of the site itself, which may be a 403 as well.
	notRefused refusal = iota
	refusedByChallenge
	// refusedByBlock is not even a challenge, for example because of the client's
	// user agent. With that of a browser there may be one.
	refusedByBlock
)

func refusalOf(status int, header http.Header) refusal {
	// Cloudflare marks every challenge page with this.
	if strings.HasPrefix(header.Get("Cf-Mitigated"), "challenge") {
		return refusedByChallenge
	}
	if status != http.StatusForbidden {
		return notRefused
	}
	server := header.Get("Server")
	// DDoS-Guard marks nothing, so there a refusal by the site costs a visit with
	// the browser too.
	if strings.HasPrefix(server, "ddos-guard") {
		return refusedByChallenge
	}
	// What comes from the site has passed the cache and says so.
	if strings.HasPrefix(server, "cloudflare") && header.Get("Cf-Cache-Status") == "" &&
		strings.HasPrefix(header.Get("Content-Type"), "text/html") {
		return refusedByBlock
	}
	return notRefused
}

// forwardClients keeps the transports, and with them their open connections.
type forwardClients struct {
	mu         sync.Mutex
	transports map[forwardRoute]*http.Transport
	// lookup is replaced in tests.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// forwardRoute is a proxy, or without one the address of the site to prefer.
type forwardRoute struct {
	proxy   Proxy
	address netip.Addr
}

// addresses are all that a site has, or none if they do not matter: a proxy
// looks up the name by itself.
func (c *forwardClients) addresses(ctx context.Context, url *neturl.URL, proxy *Proxy) []netip.Addr {
	if !goesDirectly(url, proxy) {
		return nil
	}
	lookup := c.lookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	found, err := lookup(ctx, url.Hostname())
	if err != nil {
		return nil
	}
	for i := range found {
		found[i] = found[i].Unmap()
	}
	return found
}

func goesDirectly(url *neturl.URL, proxy *Proxy) bool {
	if proxy.Key() != (Proxy{}) {
		return false
	}
	fromEnvironment, err := http.ProxyFromEnvironment(&http.Request{URL: url})
	return err == nil && fromEnvironment == nil
}

// get returns a transport that connects to address if it is set and answers.
func (c *forwardClients) get(proxy *Proxy, address netip.Addr) (*http.Transport, error) {
	key := forwardRoute{proxy: proxy.Key(), address: address}
	c.mu.Lock()
	defer c.mu.Unlock()
	if transport, ok := c.transports[key]; ok {
		return transport, nil
	}
	transport, err := browserpkg.HTTPTransport(proxy)
	if err != nil {
		return nil, fmt.Errorf("unusable proxy: %w", err)
	}
	// The client asked for the encoding it wants, and unpacks it.
	transport.DisableCompression = true
	if address.IsValid() {
		dial := transport.DialContext
		transport.DialContext = func(ctx context.Context, network, wanted string) (net.Conn, error) {
			if _, port, err := net.SplitHostPort(wanted); err == nil {
				limited, cancel := context.WithTimeout(ctx, addressTimeout)
				defer cancel()
				if conn, err := dial(limited, network, net.JoinHostPort(address.String(), port)); err == nil {
					return conn, nil
				}
			}
			return dial(ctx, network, wanted)
		}
	}
	if len(c.transports) >= maxForwardClients {
		c.closeLocked()
	}
	if c.transports == nil {
		c.transports = map[forwardRoute]*http.Transport{}
	}
	c.transports[key] = transport
	return transport, nil
}

func (c *forwardClients) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

func (c *forwardClients) closeLocked() {
	for key, transport := range c.transports {
		transport.CloseIdleConnections()
		delete(c.transports, key)
	}
}

// send goes to address if it is set. It also returns the address of the site that
// the answer came from, if that is known.
func (s *Service) send(ctx context.Context, call *forwardCall, url *neturl.URL, proxy *Proxy, known *clearance, address netip.Addr) (*http.Response, netip.Addr, error) {
	transport, err := s.clients.get(proxy, address)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	var used netip.Addr
	if goesDirectly(url, proxy) {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			if remote, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
				used = remote.AddrPort().Addr().Unmap()
			}
		}})
	}
	response, err := call.send(ctx, transport, url, known)
	return response, used, err
}

// sendCleared sends the cookies that a browser has just got.
//
// They count for the address it had, and that can depend on where it connected
// to: many providers have several public addresses for their customers and choose
// one by the destination. The site has several addresses too, and the browser does
// not tell which one it took. So if the cookies are not accepted, the others get
// their turn, and the right one is remembered.
func (s *Service) sendCleared(ctx context.Context, call *forwardCall, url *neturl.URL, proxy *Proxy, solved *clearance) (*http.Response, error) {
	first, used, err := s.send(ctx, call, url, proxy, solved, solved.acceptedAt())
	if err != nil {
		return nil, err
	}
	if refusalOf(first.StatusCode, first.Header) == notRefused {
		solved.acceptAt(used)
		return first, nil
	}
	for _, address := range s.clients.addresses(ctx, url, proxy) {
		if address == used {
			continue
		}
		response, used, err := s.send(ctx, call, url, proxy, solved, address)
		if err != nil {
			continue
		}
		if refusalOf(response.StatusCode, response.Header) == notRefused {
			_ = first.Body.Close()
			solved.acceptAt(used)
			return response, nil
		}
		_ = response.Body.Close()
	}
	s.currentLogger().Warn("the site does not accept the browser's cookies from another program", "host", url.Hostname())
	return first, nil
}

// forward may start a browser. The caller closes the body of the answer.
func (s *Service) forward(ctx context.Context, target *forwardTarget, call *forwardCall) (*http.Response, error) {
	proxy := target.proxy
	if proxy == nil {
		proxy = s.currentConfig().DefaultProxy
	}
	url := target.url.String()
	if target.fresh {
		s.clearances.forget(url, proxy)
	}
	known := s.clearances.get(url, proxy)
	response, used, err := s.send(ctx, call, target.url, proxy, known, known.acceptedAt())
	if err != nil {
		return nil, err
	}
	switch refusalOf(response.StatusCode, response.Header) {
	case notRefused:
		known.acceptAt(used)
		return response, nil
	case refusedByBlock:
		if known != nil {
			return response, nil
		}
	}

	// The site itself has not seen the request, so sending it again is safe
	// whatever it does.
	_ = response.Body.Close()
	solved, err := s.solveFor(ctx, url, proxy, known)
	if err != nil {
		return nil, err
	}
	return s.sendCleared(ctx, call, target.url, proxy, solved)
}

// handleForward is for the requests with x-hostname, whatever their path.
func (s *Server) handleForward(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, err error) {
		writeJSON(w, status, map[string]any{"error": err.Error(), "status_code": status})
	}
	target, err := newForwardTarget(r)
	if err != nil {
		fail(http.StatusBadRequest, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxForwardedBodyBytes))
	if err != nil {
		fail(http.StatusBadRequest, errors.New("cannot read the request body"))
		return
	}

	call := &forwardCall{method: r.Method, header: r.Header, body: body}
	response, err := s.service.forward(r.Context(), target, call)
	if err != nil {
		s.currentLogger().Error("forwarding failed", "err", err)
		fail(http.StatusBadGateway, err)
		return
	}
	defer response.Body.Close()
	if err := passOn(w, response); err != nil {
		s.currentLogger().Warn("an answer was not passed on completely", "host", target.url.Hostname(), "err", err)
		// The only way left to tell the client that something is missing.
		panic(http.ErrAbortHandler)
	}
}

// passOn gives the client the answer of the site unchanged, and its body as it
// comes in.
func passOn(w http.ResponseWriter, response *http.Response) error {
	header := endToEnd(response.Header)
	// It would send the client to a port of this machine.
	header.Del("Alt-Svc")
	if _, ok := header["Content-Type"]; !ok {
		// Otherwise net/http guesses one.
		header["Content-Type"] = nil
	}
	for name, values := range header {
		w.Header()[name] = slices.Clone(values)
	}
	w.WriteHeader(response.StatusCode)

	control := http.NewResponseController(w)
	buffer := make([]byte, 64<<10)
	for {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			if _, err := w.Write(buffer[:n]); err != nil {
				return err
			}
			_ = control.Flush()
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
