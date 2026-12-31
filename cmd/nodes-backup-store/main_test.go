package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testPKI struct {
	caCert    *x509.Certificate
	caKey     *ecdsa.PrivateKey
	caPEM     []byte
	caPool    *x509.CertPool
	serialSeq int64
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-platform-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	return &testPKI{caCert: cert, caKey: key, caPEM: caPEM, caPool: pool, serialSeq: 1}
}

func (p *testPKI) issueServer(t *testing.T, dnsName string) (certPEM, keyPEM []byte, serial *big.Int) {
	t.Helper()
	p.serialSeq++
	serial = big.NewInt(p.serialSeq)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		serial
}

func (p *testPKI) issueClient(t *testing.T, uriSAN string) tls.Certificate {
	t.Helper()
	p.serialSeq++
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var uris []*url.URL
	if uriSAN != "" {
		u, err := url.Parse(uriSAN)
		if err != nil {
			t.Fatal(err)
		}
		uris = []*url.URL{u}
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(p.serialSeq),
		Subject:      pkix.Name{CommonName: "workload"},
		URIs:         uris,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func startTestServer(t *testing.T, pki *testPKI) (baseURL, dataDir, tlsDir string, initialSerial *big.Int) {
	t.Helper()
	dataDir = t.TempDir()
	tlsDir = t.TempDir()
	certPEM, keyPEM, serial := pki.issueServer(t, "ws-proof.nodes.example.org")
	if err := os.WriteFile(filepath.Join(tlsDir, "server.crt"), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tlsDir, "server.key"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tlsDir, "trust-anchors.pem"), pki.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	reloader := newTLSReloader(tlsDir, defaultAllowedSAN, log)
	store, err := newStore(dataDir, defaultAllowedSAN, log)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(ln, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return reloader.config()
		},
	})
	srv := &http.Server{Handler: store}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String(), dataDir, tlsDir, serial
}

func clientWithCert(pki *testPKI, cert *tls.Certificate) *http.Client {
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pki.caPool,
		ServerName: "ws-proof.nodes.example.org",
	}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
}

func TestResticRESTv2AndMTLS(t *testing.T) {
	pki := newTestPKI(t)
	baseURL, dataDir, _, _ := startTestServer(t, pki)

	goodCert := pki.issueClient(t, defaultAllowedSAN)
	goodClient := clientWithCert(pki, &goodCert)

	// 1. Missing client certificate is rejected at TLS handshake.
	noCertClient := clientWithCert(pki, nil)
	if _, err := noCertClient.Head(baseURL + "/config"); err == nil {
		t.Fatal("expected missing client cert to be rejected")
	}

	// 2. Wrong URI SAN client certificate is rejected at TLS handshake.
	wrongCert := pki.issueClient(t, "urn:qits:principal:application:some-other-service")
	wrongClient := clientWithCert(pki, &wrongCert)
	if _, err := wrongClient.Head(baseURL + "/config"); err == nil {
		t.Fatal("expected wrong URI SAN client cert to be rejected")
	}

	// 3. Init repository layout via POST /?create=true.
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/?create=true", nil)
	res, err := goodClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("init status = %d, want 200", res.StatusCode)
	}

	// 4. Config HEAD (404), POST (200), duplicate POST (403), HEAD (200), GET (200), DELETE (200).
	res, err = goodClient.Head(baseURL + "/config")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD missing config = %d, want 404", res.StatusCode)
	}

	cfgPayload := []byte("encrypted-restic-config-bytes")
	res, err = goodClient.Post(baseURL+"/config", "application/octet-stream", bytes.NewReader(cfgPayload))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST config = %d, want 200", res.StatusCode)
	}

	res, err = goodClient.Post(baseURL+"/config", "application/octet-stream", bytes.NewReader(cfgPayload))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("duplicate POST config = %d, want 403", res.StatusCode)
	}

	res, err = goodClient.Head(baseURL + "/config")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength != int64(len(cfgPayload)) {
		t.Fatalf("HEAD config = %d len=%d", res.StatusCode, res.ContentLength)
	}

	res, err = goodClient.Get(baseURL + "/config")
	if err != nil {
		t.Fatal(err)
	}
	gotCfg, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Equal(gotCfg, cfgPayload) {
		t.Fatalf("GET config = %q, want %q", gotCfg, cfgPayload)
	}

	// 5. Data pack PUT, HEAD, GET, Range GET, LIST (v2), DELETE.
	blobID := strings.Repeat("ab", 32)
	blobData := []byte("0123456789abcdef-pack-payload")
	res, err = goodClient.Post(baseURL+"/data/"+blobID, "application/octet-stream", bytes.NewReader(blobData))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST data blob = %d, want 200", res.StatusCode)
	}
	// Verify sharded path on disk.
	if _, err := os.Stat(filepath.Join(dataDir, "data", "ab", blobID)); err != nil {
		t.Fatalf("expected sharded data file: %v", err)
	}

	// Range request (required by restic).
	rangeReq, _ := http.NewRequest(http.MethodGet, baseURL+"/data/"+blobID, nil)
	rangeReq.Header.Set("Range", "bytes=4-9")
	res, err = goodClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	partial, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusPartialContent || string(partial) != "456789" {
		t.Fatalf("range GET = %d %q, want 206 '456789'", res.StatusCode, partial)
	}

	// List data v2.
	listReq, _ := http.NewRequest(http.MethodGet, baseURL+"/data/", nil)
	listReq.Header.Set("Accept", resticMediaV2)
	res, err = goodClient.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	var listed []listEntry
	if err := json.NewDecoder(res.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if len(listed) != 1 || listed[0].Name != blobID || listed[0].Size != int64(len(blobData)) {
		t.Fatalf("listed data = %+v", listed)
	}

	// Keys, locks, snapshots, index round-trip.
	for _, kind := range []string{"keys", "locks", "snapshots", "index"} {
		id := strings.Repeat("12", 32)
		res, err = goodClient.Post(baseURL+"/"+kind+"/"+id, "application/octet-stream", strings.NewReader("payload-"+kind))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("POST %s = %d", kind, res.StatusCode)
		}
		res, err = goodClient.Get(baseURL + "/" + kind + "/")
		if err != nil {
			t.Fatal(err)
		}
		var items []listEntry
		if err := json.NewDecoder(res.Body).Decode(&items); err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if len(items) != 1 || items[0].Name != id {
			t.Fatalf("list %s = %+v", kind, items)
		}
		delReq, _ := http.NewRequest(http.MethodDelete, baseURL+"/"+kind+"/"+id, nil)
		res, err = goodClient.Do(delReq)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("DELETE %s = %d", kind, res.StatusCode)
		}
	}

	// 6. Path traversal and invalid ID refusal.
	for _, badPath := range []string{
		"/data/../config",
		"/data/%2e%2e/config",
		"/data/not-hex",
		"/data/" + strings.Repeat("AB", 32), // uppercase rejected
		"/unknown/" + blobID,
	} {
		res, err = goodClient.Get(baseURL + badPath)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest && res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 400 or 404", badPath, res.StatusCode)
		}
	}

	// 7. Symlink refusal (O_NOFOLLOW).
	symID := strings.Repeat("cd", 32)
	if err := os.Symlink("/etc/passwd", filepath.Join(dataDir, "keys", symID)); err != nil {
		t.Fatal(err)
	}
	res, err = goodClient.Get(baseURL + "/keys/" + symID)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("GET symlink = %d, want 403", res.StatusCode)
	}

	// 8. Delete config.
	delCfg, _ := http.NewRequest(http.MethodDelete, baseURL+"/config", nil)
	res, err = goodClient.Do(delCfg)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("DELETE config = %d, want 200", res.StatusCode)
	}
}

func TestHotCertReload(t *testing.T) {
	pki := newTestPKI(t)
	baseURL, _, tlsDir, firstSerial := startTestServer(t, pki)

	goodCert := pki.issueClient(t, defaultAllowedSAN)
	client := clientWithCert(pki, &goodCert)
	// Disable keep-alives so each request performs a fresh TLS handshake to observe the reloaded leaf cert.
	client.Transport.(*http.Transport).DisableKeepAlives = true

	res, err := client.Head(baseURL + "/config")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.TLS == nil || len(res.TLS.PeerCertificates) == 0 || res.TLS.PeerCertificates[0].SerialNumber.Cmp(firstSerial) != 0 {
		t.Fatalf("initial server serial = %v, want %v", res.TLS.PeerCertificates[0].SerialNumber, firstSerial)
	}

	// Rotate server cert+key on disk with a newer mtime.
	newCertPEM, newKeyPEM, secondSerial := pki.issueServer(t, "ws-proof.nodes.example.org")
	future := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(filepath.Join(tlsDir, "server.crt"), newCertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tlsDir, "server.key"), newKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(tlsDir, "server.crt"), future, future)
	_ = os.Chtimes(filepath.Join(tlsDir, "server.key"), future, future)

	res, err = client.Head(baseURL + "/config")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.TLS == nil || len(res.TLS.PeerCertificates) == 0 || res.TLS.PeerCertificates[0].SerialNumber.Cmp(secondSerial) != 0 {
		t.Fatalf("reloaded server serial = %v, want %v", res.TLS.PeerCertificates[0].SerialNumber, secondSerial)
	}
}
