package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"
)

// HTTPClient calls the control service. It resolves a name of the service for each connection, and keeps the addresses
// of each name that worked: when no DNS answers, as after a start without a network that is complete, it dials the last ones. The
// certificate is checked against the name either way. It follows no redirect and uses no proxy: the token of a join
// goes to the named service, and to nobody else.
func HTTPClient(known map[string][]netip.Addr, keep func(host string, addrs []netip.Addr)) *http.Client {
	return httpClient(known, keep, net.DefaultResolver.LookupNetIP, nil)
}

func httpClient(known map[string][]netip.Addr, keep func(host string, addrs []netip.Addr), lookup func(ctx context.Context, network, host string) ([]netip.Addr, error), roots *x509.CertPool) *http.Client {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	// shake checks the certificate, before an address counts as one that worked.
	shake := func(ctx context.Context, c net.Conn, host string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		conn := tls.Client(c, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: host, NextProtos: []string{"h2", "http/1.1"}})
		if err := conn.HandshakeContext(ctx); err != nil {
			_ = c.Close()
			return nil, err
		}
		return conn, nil
	}
	last := map[string][]netip.Addr{} // of dial, which is never called twice at once
	maps.Copy(last, known)
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		asking, cancel := context.WithTimeout(ctx, 5*time.Second)
		addrs, err := lookup(asking, "ip", host)
		cancel()
		if err != nil || len(addrs) == 0 {
			if len(last[host]) == 0 {
				return nil, errors.Join(err, errors.New("no address of the control service is known"))
			}
			addrs = last[host]
		}
		var errs []error
		for _, a := range addrs {
			c, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
			if err == nil {
				c, err = shake(ctx, c, host)
			}
			if err == nil {
				slices.SortFunc(addrs, netip.Addr.Compare)
				if keep != nil && !slices.Equal(addrs, last[host]) {
					keep(host, addrs)
				}
				last[host] = addrs
				return c, nil
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}
	one := make(chan struct{}, 1)
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				select {
				case one <- struct{}{}:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				defer func() { <-one }()
				return dial(ctx, network, address)
			},
			IdleConnTimeout: 2 * time.Minute, MaxIdleConns: 4,
			MaxResponseHeaderBytes: 64 << 10, ForceAttemptHTTP2: true,
		},
	}
}
