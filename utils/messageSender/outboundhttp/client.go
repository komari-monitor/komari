// Package outboundhttp provides the HTTP client used by configurable notification senders.
package outboundhttp

// Function index: L24 NewClient L28 ipv6FirstDialContext

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"time"
)

var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = ipv6FirstDialContext(net.DefaultResolver.LookupIPAddr, dialer.DialContext)
	return t
}()

// NewClient returns an HTTP client that prefers IPv6 for dual-stack endpoints
// while still trying IPv4 when IPv6 is unavailable.
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: transport, Timeout: timeout}
}

func ipv6FirstDialContext(
	lookup func(context.Context, string) ([]net.IPAddr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return dial(ctx, network, address)
		}

		addresses, err := lookup(ctx, host)
		if err != nil || len(addresses) == 0 {
			return dial(ctx, network, address)
		}
		slices.SortStableFunc(addresses, func(a, b net.IPAddr) int {
			a6, b6 := a.IP.To4() == nil, b.IP.To4() == nil
			if a6 == b6 {
				return 0
			}
			if a6 {
				return -1
			}
			return 1
		})

		var errs []error
		for _, ipAddr := range addresses {
			conn, err := dial(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}
}
