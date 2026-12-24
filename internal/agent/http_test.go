package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"
)

// Without a DNS the last address counts, the certificate is still checked, and no redirect is followed.
func TestCallingWithoutADNS(t *testing.T) {
	var asked []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Host)
		http.Redirect(w, r, "https://elsewhere.example.com/", http.StatusTemporaryRedirect)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	roots := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	u, _ := url.Parse(srv.URL)
	_, port, _ := net.SplitHostPort(u.Host)
	here := []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	var fail error
	lookup := func(context.Context, string, string) ([]netip.Addr, error) {
		if fail != nil {
			return nil, fail
		}
		return here, nil
	}
	get := func(c *http.Client, host string) error {
		c.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, _ := http.NewRequestWithContext(ctx, "GET", "https://"+host+":"+port, nil)
		res, err := c.Do(r)
		if err != nil {
			return err
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusTemporaryRedirect {
			t.Errorf("status %d: the redirect was followed", res.StatusCode)
		}
		return nil
	}
	var kept []netip.Addr
	through := func(known []netip.Addr, keep func([]netip.Addr)) *http.Client {
		return newLine(Outside{Lookup: lookup, Roots: roots}, known, keep).client()
	}
	c := through(nil, func(a []netip.Addr) { kept = a })
	fail = errors.New("no DNS")
	if err := get(c, "example.com"); err == nil {
		t.Error("a name without an address")
	}
	fail = nil
	if err := get(c, "example.com"); err != nil || len(kept) != 1 || kept[0] != here[0] {
		t.Fatalf("%v, kept %v", err, kept)
	}
	fail = errors.New("no DNS")
	if err := get(c, "example.com"); err != nil {
		t.Errorf("the last address: %v", err)
	}
	if err := get(through(kept, nil), "example.com"); err != nil {
		t.Errorf("the last address after a start: %v", err)
	}
	fail, here = nil, []netip.Addr{netip.MustParseAddr("127.0.0.9")}
	keep := func(a []netip.Addr) { t.Errorf("%v of a DNS that lies are kept", a) }
	if err := get(through(kept, keep), "nodes-control.example.net"); err == nil {
		t.Error("another name than the certificate's")
	}
	fail = errors.New("no DNS")
	var wrong *tls.CertificateVerificationError
	if err := get(through(kept, nil), "nodes-control.example.net"); !errors.As(err, &wrong) {
		t.Errorf("another name than the certificate's: %v", err)
	}
	if len(asked) != 3 {
		t.Errorf("%q", asked)
	}
}
