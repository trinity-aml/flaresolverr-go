package browser

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestAProxyFromAURL(t *testing.T) {
	for raw, want := range map[string]Proxy{
		"http://proxy:8080":               {URL: "http://proxy:8080"},
		"proxy:8080":                      {URL: "http://proxy:8080"},
		" socks5://u:p%40ss@[::1]:1080/ ": {URL: "socks5://[::1]:1080", Username: "u", Password: "p@ss"},
		"user:pa:ss@proxy:1":              {URL: "http://proxy:1", Username: "user", Password: "pa:ss"},
	} {
		got, err := ProxyFromURL(raw)
		if err != nil || *got != want {
			t.Errorf("%q is %+v, %v, want %+v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "proxy", "ftp://proxy:1", "http://user:secret@", "http://u:sec%zzret@proxy:1"} {
		if got, err := ProxyFromURL(raw); err == nil {
			t.Errorf("%q is %+v, want an error", raw, got)
		}
	}
}

func TestHostNames(t *testing.T) {
	for raw, want := range map[string]string{
		"https://WWW.Site.test:8443/x": "www.site.test",
		"https://пример.рф/":           "xn--e1afmkfd.xn--p1ai",
		"http://[::1]:80/":             "[::1]",
		"http://my_host/":              "my_host",
	} {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := HostName(parsed); got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
}

// socks4Proxy connects everybody to target, unless refuse is set, and reports the
// user and the host it was asked for.
func socks4Proxy(t *testing.T, target string, refuse bool) (address string, asked chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	asked = make(chan string, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				head := make([]byte, 8)
				if _, err := io.ReadFull(reader, head); err != nil {
					return
				}
				user, _ := reader.ReadString(0)
				host := net.IP(head[4:8]).String() + "\x00"
				if head[4] == 0 {
					host, _ = reader.ReadString(0)
				}
				asked <- user[:len(user)-1] + "@" + host[:len(host)-1]
				if refuse {
					_, _ = conn.Write([]byte{0, 0x5b, 0, 0, 0, 0, 0, 0})
					return
				}
				upstream, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer upstream.Close()
				answer := binary.BigEndian.AppendUint16([]byte{0, 0x5a}, 0)
				_, _ = conn.Write(append(answer, 0, 0, 0, 0))
				go func() { _, _ = io.Copy(upstream, reader) }()
				_, _ = io.Copy(conn, upstream)
			}()
		}
	}()
	return listener.Addr().String(), asked
}

// net/http has no socks4, and the browsers do.
func TestSOCKS4(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Host))
	}))
	defer site.Close()

	address, asked := socks4Proxy(t, site.Listener.Addr().String(), false)
	transport, err := HTTPTransport(&Proxy{URL: "socks4://" + address, Username: "me"})
	if err != nil {
		t.Fatal(err)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	for _, tc := range []struct{ url, want string }{
		// The proxy looks up the name. Nobody else could find this one.
		{"http://site.test/", "me@site.test"},
		{"http://192.0.2.7:81/", "me@192.0.2.7"},
	} {
		response, err := client.Get(tc.url)
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if got := <-asked; got != tc.want {
			t.Errorf("the proxy was asked for %q, want %q", got, tc.want)
		}
		if want, _ := url.Parse(tc.url); string(body) != want.Host {
			t.Errorf("%s was answered for %q", tc.url, body)
		}
	}

	address, _ = socks4Proxy(t, "", true)
	if transport, err = HTTPTransport(&Proxy{URL: "socks4://" + address}); err != nil {
		t.Fatal(err)
	}
	if response, err := (&http.Client{Transport: transport}).Get("http://site.test/"); err == nil {
		_ = response.Body.Close()
		t.Error("a refusal of the proxy must be an error")
	}
}

func TestAnUnusableProxyIsNeverLeftOut(t *testing.T) {
	for _, raw := range []string{"ftp://proxy:1", "http://proxy", "nonsense"} {
		if _, err := HTTPTransport(&Proxy{URL: raw}); err == nil {
			t.Errorf("%q was accepted", raw)
		}
	}
}
