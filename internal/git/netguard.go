package git

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrForbiddenAddress means a clone tried to connect somewhere that isn't the public
// internet: loopback, a private network, the cloud metadata service, and so on.
var ErrForbiddenAddress = errors.New("the repository host resolves to an address that is not on the public internet")

// ErrTooLarge means the repository went over one of the clone limits.
var ErrTooLarge = errors.New("the repository is over the size limit")

// blockedPrefixes are ranges that publicAddr's netip checks don't already cover but
// that never hold a public Git host. Several embed or translate to an IPv4 address
// (NAT64, 6to4, Teredo), so allowing them would let an IPv6 address reach a private
// IPv4 one.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT, also used inside some clouds
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64
	netip.MustParsePrefix("2001::/32"),       // Teredo
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("2002::/16"),       // 6to4
}

// ipv6Global is the only IPv6 block assigned for global unicast. Everything outside
// it is special-purpose.
var ipv6Global = netip.MustParsePrefix("2000::/3")

// publicAddr reports whether a is an address a public Git host could have.
func publicAddr(a netip.Addr) bool {
	// ::ffff:127.0.0.1 is 127.0.0.1. Unmap first, or every IPv4 rule is bypassed by
	// writing the address in its IPv6 form.
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() ||
		a.IsLinkLocalUnicast() || a.IsUnspecified() || a.IsMulticast() {
		return false
	}
	if a.Is6() && !ipv6Global.Contains(a) {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// guardConnect runs after DNS and before connect(), on the address the socket is about
// to use. Checking here rather than resolving the name first and checking that answer
// is what defeats DNS rebinding: a name that answers "public" to a check and "private"
// to the connection can't win, because there is only one answer, and it is this one.
// Redirects go through the same dialer, so a redirect to an internal host fails too.
func guardConnect(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %q", ErrForbiddenAddress, address)
	}
	if !publicAddr(ap.Addr()) {
		return fmt.Errorf("%w (%s)", ErrForbiddenAddress, ap.Addr())
	}
	return nil
}

// newHTTPClient is the only HTTP client clones use.
func newHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: guardConnect}
	transport := &http.Transport{
		// No proxy, even if HTTPS_PROXY is set: through a proxy, the dialer would check
		// the proxy's address and the proxy would connect wherever it was asked to.
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{
		Transport: &budgetTransport{next: transport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return errors.New("refusing a redirect away from https")
			}
			return nil
		},
	}
}

// budget is how many response bytes one clone may still read. A clone is many HTTP
// requests, so the limit lives in the request context rather than on one response.
type budget struct{ remaining atomic.Int64 }

type budgetKey struct{}

func withBudget(ctx context.Context, bytes int64) context.Context {
	b := &budget{}
	b.remaining.Store(bytes)
	return context.WithValue(ctx, budgetKey{}, b)
}

// budgetTransport counts every response byte against the clone's budget. A request
// with no budget fails: this client exists only for clones, and an uncounted request
// would be a way around the limit.
type budgetTransport struct{ next http.RoundTripper }

func (t *budgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b, ok := req.Context().Value(budgetKey{}).(*budget)
	if !ok {
		return nil, errors.New("git: request without a download budget")
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &countedBody{ReadCloser: resp.Body, b: b}
	return resp, nil
}

type countedBody struct {
	io.ReadCloser
	b *budget
}

func (c *countedBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if c.b.remaining.Add(-int64(n)) < 0 {
		return n, ErrTooLarge
	}
	return n, err
}
