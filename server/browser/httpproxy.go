package browser

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// HTTPTransport sends requests of our own, not those of a browser, through a
// proxy. Without one it goes by HTTP_PROXY and the like, as the browsers do: a
// site must see the same address both times.
//
// It knows every proxy the browsers know, and a proxy it cannot use is an error.
func HTTPTransport(proxy *Proxy) (*http.Transport, error) {
	const connectTimeout = 30 * time.Second
	dialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: connectTimeout,
		// Not automatic with a dialer of our own. Cloudflare is stricter with
		// clients that speak only HTTP/1.1.
		ForceAttemptHTTP2: true,
		IdleConnTimeout:   90 * time.Second,
	}
	if proxy == nil || strings.TrimSpace(proxy.URL) == "" {
		return transport, nil
	}

	scheme, hostPort, err := ParseProxyURL(proxy.URL)
	if err != nil {
		return nil, err
	}
	if scheme == "socks4" {
		// net/http does not know this one.
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, _, address string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			return dialSOCKS4(ctx, dialer, hostPort, proxy.Username, address)
		}
		return transport, nil
	}
	address := &url.URL{Scheme: scheme, Host: hostPort}
	if proxy.Username != "" || proxy.Password != "" {
		address.User = url.UserPassword(proxy.Username, proxy.Password)
	}
	transport.Proxy = http.ProxyURL(address)
	return transport, nil
}

// dialSOCKS4 has the proxy look up the name (SOCKS4a), as it does for the other
// kinds: the DNS server of this machine is not to learn it.
func dialSOCKS4(ctx context.Context, dialer *net.Dialer, proxy, user, address string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("invalid port %q", portText)
	}

	request := binary.BigEndian.AppendUint16([]byte{4, 1}, uint16(port))
	if ip := net.ParseIP(host).To4(); ip != nil {
		request = append(append(append(request, ip...), user...), 0)
	} else {
		request = append(append(append(request, 0, 0, 0, 1), user...), 0)
		request = append(append(request, host...), 0)
	}

	conn, err := dialer.DialContext(ctx, "tcp", proxy)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	var answer [8]byte
	if _, err = conn.Write(request); err == nil {
		_, err = io.ReadFull(conn, answer[:])
	}
	if err == nil && answer[1] != 0x5a {
		err = fmt.Errorf("the proxy refused the connection with code %#x", answer[1])
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socks4 proxy: %w", err)
	}
	return conn, nil
}

// ProxyFromURL reads a proxy written as one URL, with the credentials in it.
func ProxyFromURL(raw string) (*Proxy, error) {
	raw = strings.TrimSpace(raw)
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		// The text of the error would repeat the password.
		return nil, fmt.Errorf("the proxy is not a valid URL")
	}
	proxy := &Proxy{Username: parsed.User.Username()}
	proxy.Password, _ = parsed.User.Password()
	parsed.User = nil

	scheme, hostPort, err := ParseProxyURL(parsed.String())
	if err != nil {
		return nil, err
	}
	proxy.URL = scheme + "://" + hostPort
	return proxy, nil
}
