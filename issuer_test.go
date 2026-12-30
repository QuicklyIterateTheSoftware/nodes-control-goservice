package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/public-ingress-golib"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

// entryHost is the public host of the project in this test.
const entryHost = "nodes.public.example.test"

// What the entry says of a key it refuses.
var (
	errUntrusted = errors.New("no trusted issuer key has its kid")
	errEnded     = errors.New("its key id is ended")
)

// testPKI is a test CA, with the entry's server certificate and the service's workload certificate.
type testPKI struct {
	ca   *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
	next int64
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test anchors"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	p := &testPKI{ca: ca, key: key, pool: x509.NewCertPool(), next: 1}
	p.pool.AddCert(ca)
	return p
}

// leaf is a certificate for the names dns, of principal when it is not "".
func (p *testPKI) leaf(t *testing.T, dns []string, principal string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p.next++
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(p.next), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: dns,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	if principal != "" {
		tmpl.URIs = []*url.URL{{Scheme: "urn", Opaque: "qits:principal:" + principal}}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// testWorkload gives one workload certificate.
type testWorkload struct{ cert tls.Certificate }

func (w testWorkload) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return &w.cert, nil
}

// entry is a public entry as far as the download keys go: it grants every claim, and keeps for each session what the
// issuer lines said, as the public entries do.
type entry struct {
	t    *testing.T
	addr string
	ln   net.Listener

	mu       sync.Mutex
	sessions []*entrySession
	// lines is every control line the service sent, each marked with the number of its session.
	lines []string
	// cur is the session whose claim was granted last: the one that checks keys.
	cur *entrySession
}

// entrySession is what one session of the entry knows.
type entrySession struct {
	n       int
	ys      *yamux.Session
	trusted []ed25519.PublicKey
	// ended is each ended key id, with the Unix second until which it is refused.
	ended map[string]int64
	// atKeys is the session as it was when issuer-keys came: what it answered from the first moment it trusted the
	// issuer.
	atKeys *entrySession
}

// check is the entry's check of a download key at now.
func (s *entrySession) check(key string, now time.Time) error {
	p, err := downloadkey.Parse(key)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(s.trusted, func(k ed25519.PublicKey) bool { return downloadkey.KID(k) == p.KID })
	if i < 0 {
		return errUntrusted
	}
	if !p.Verify(s.trusted[i]) {
		return errors.New("the signature does not verify")
	}
	if !p.Live(now) {
		return errors.New("the key has expired")
	}
	if until, ok := s.ended[downloadkey.IDText(p.ID)]; ok && now.Unix() < until {
		return errEnded
	}
	return nil
}

func startEntry(t *testing.T, p *testPKI) *entry {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &entry{t: t, addr: ln.Addr().String(), ln: ln}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{publicingress.ALPN},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: p.pool, Certificates: []tls.Certificate{p.leaf(t, []string{entryHost}, "")}}
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(tls.Server(raw, cfg))
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sessions {
			_ = s.ys.Close()
		}
	})
	return f
}

func (f *entry) handle(tc *tls.Conn) {
	defer tc.Close()
	if err := tc.Handshake(); err != nil || tc.ConnectionState().NegotiatedProtocol != publicingress.ALPN {
		return
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	ys, err := yamux.Server(tc, cfg)
	if err != nil {
		return
	}
	defer ys.Close()
	control, err := ys.AcceptStream()
	if err != nil {
		return
	}
	f.mu.Lock()
	s := &entrySession{n: len(f.sessions) + 1, ys: ys, ended: map[string]int64{}}
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	sc := bufio.NewScanner(control)
	sc.Buffer(make([]byte, 4096), 64<<10)
	for sc.Scan() {
		var m publicingress.Message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			f.t.Errorf("session %d: %q is no line: %v", s.n, sc.Text(), err)
			return
		}
		f.mu.Lock()
		f.lines = append(f.lines, fmt.Sprintf("%d %s", s.n, sc.Text()))
		switch m.Op {
		case publicingress.OpClaim:
			f.cur = s
		case publicingress.OpEnded:
			for _, e := range m.Ended {
				s.ended[e.ID] = max(s.ended[e.ID], e.Until)
			}
		case publicingress.OpIssuerKeys:
			s.trusted = nil
			for _, k := range m.Keys {
				raw, err := base64.RawURLEncoding.Strict().DecodeString(k)
				if err != nil || len(raw) != ed25519.PublicKeySize {
					f.t.Errorf("session %d: %q is not a public key", s.n, k)
					continue
				}
				s.trusted = append(s.trusted, raw)
			}
			s.atKeys = &entrySession{n: s.n, trusted: s.trusted, ended: maps.Clone(s.ended)}
		}
		f.mu.Unlock()
		if m.Op == publicingress.OpClaim {
			raw, _ := json.Marshal(publicingress.Message{Op: publicingress.OpClaimed, Prefixes: m.Prefixes, Task: "entry-1"})
			if _, err := control.Write(append(raw, '\n')); err != nil {
				return
			}
		}
	}
}

// session is the session that checks keys now, as it is now.
func (f *entry) session() entrySession {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cur == nil {
		return entrySession{}
	}
	s := *f.cur
	s.ended = maps.Clone(s.ended)
	return s
}

// check is the entry's answer to a request with key now.
func (f *entry) check(key string) error {
	s := f.session()
	return s.check(key, time.Now())
}

// drop ends the session that checks keys, as a restart of the entry does.
func (f *entry) drop() {
	f.mu.Lock()
	s := f.cur
	f.mu.Unlock()
	_ = s.ys.Close()
}

// sessionLines are the lines of session n, without its number.
func (f *entry) sessionLines(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, l := range f.lines {
		if rest, ok := strings.CutPrefix(l, fmt.Sprintf("%d ", n)); ok {
			out = append(out, rest)
		}
	}
	return out
}

// soon waits until ok holds, polling.
func soon(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 5 s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The whole chain of a download key: the service issues it in a join token, ends it, and the real publicingress client
// tells an entry, which refuses the key from then on; an entry that restarts knows every ended key before it trusts
// the issuer.
func TestTheEntryRefusesTheDownloadKeysThatEnded(t *testing.T) {
	e := testkit.Start(t)
	// The entry goes by the real clock, and the client sends no end that has passed by it: the service's clock starts
	// at the same second.
	e.Clock.Set(time.Now().UTC().Truncate(time.Second))
	e.Sync(t, "laptop", "nas", "box", "spare")
	ctx := t.Context()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// The service as main wires it: the issuer from its key, its ends to the sessions, registered by servePublic.
	issuer, err := newIssuer(ctx, e.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	recorded := e.Nodes.EndKey
	e.Nodes.EndKey = func(id string, until time.Time) {
		recorded(id, until)
		issuer.End(id, until)
	}
	p := newTestPKI(t)
	f := startEntry(t, p)
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/x")
	t.Setenv(publicingress.EnvEndpointHost, entryHost)
	t.Setenv(publicingress.EnvEndpointPort, "8443")
	publicOptions = func(o *publicingress.Options) {
		o.Address, o.Roots, o.Workload = f.addr, p.pool, testWorkload{p.leaf(t, nil, "application:nodes-control")}
		o.ReleaseGrace, o.DrainTimeout = 10*time.Millisecond, time.Second
	}
	t.Cleanup(func() { publicOptions = func(*publicingress.Options) {} })
	serving, stop := context.WithCancel(ctx)
	entrance := newDoor(e.Nodes, quiet)
	entrance.Hold() // one session for the whole test
	done := servePublic(serving, entrance, server.Deps{Nodes: e.Nodes, Log: quiet}, issuer, noToken{}, quiet)
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the registration did not end")
		}
	})

	type issued struct {
		key, id string
		expiry  int64
	}
	keyOf := func(token string) issued {
		t.Helper()
		key, ok := downloadkey.FromToken(token, nodes.TokenPrefix)
		if !ok {
			t.Fatalf("no download key in %s", token)
		}
		parsed, err := downloadkey.Parse(key)
		if err != nil {
			t.Fatal(err)
		}
		return issued{key, downloadkey.IDText(parsed.ID), parsed.Expiry.Unix()}
	}
	valid := func(what string, k issued) {
		t.Helper()
		if err := f.check(k.key); err != nil {
			t.Errorf("%s: the entry refuses the key: %v", what, err)
		}
	}
	// refused waits for the entry to hear of the end; it refuses the key until the key expires.
	refused := func(what string, k issued) {
		t.Helper()
		soon(t, what+": the entry refuses the key", func() bool { return errors.Is(f.check(k.key), errEnded) })
		if until := f.session().ended[k.id]; until != k.expiry {
			t.Errorf("%s: ended until %d, not the expiry %d", what, until, k.expiry)
		}
	}
	revoke := func(target string) {
		t.Helper()
		e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/"+target+"/join-token", nil, nil)
	}

	soon(t, "the entry trusts the issuer", func() bool { return f.session().trusted != nil })
	pub, err := e.Nodes.IssuerKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keysLine := `{"op":"issuer-keys","keys":["` + base64.RawURLEncoding.EncodeToString(pub) + `"]}`
	if got := f.sessionLines(1); len(got) != 2 || !strings.HasPrefix(got[0], `{"op":"claim"`) || got[1] != keysLine {
		t.Fatalf("with nothing ended, the first session has:\n%s", strings.Join(got, "\n"))
	}

	// 1. The key of a fresh token is valid.
	revoked := keyOf(e.Token(t, "laptop"))
	valid("a fresh token", revoked)

	// 2. A token taken back ends its key at once.
	revoke("laptop")
	refused("a token taken back", revoked)

	// 3. A token replaced ends its key at once; that of the new one is valid.
	replaced := keyOf(e.Token(t, "nas"))
	valid("the token before", replaced)
	replacing := keyOf(e.Token(t, "nas"))
	refused("a token replaced", replaced)
	valid("the token that replaced it", replacing)

	// 4. A used token's key works on for 15 minutes, then it ends.
	used := e.Token(t, "box")
	usedKey := keyOf(used)
	e.Must(t, "", "POST", "/join", testkit.JoinBody(used, "box"), nil)
	e.Clock.Add(nodes.UsedKeyLife - time.Second)
	if err := e.Nodes.TellEnded(ctx); err != nil {
		t.Fatal(err)
	}
	// What the service ends reaches a session in order: once the entry refuses the key of a token taken back after
	// the join, it would have heard of the used one too.
	marker := keyOf(e.Token(t, "spare"))
	revoke("spare")
	refused("a token taken back after the join", marker)
	valid("a used token, just before its 15 minutes", usedKey)
	e.Clock.Add(time.Second)
	if err := e.Nodes.TellEnded(ctx); err != nil {
		t.Fatal(err)
	}
	refused("a used token after 15 minutes", usedKey)

	// 5. The entry restarts: the new session has every ended key before the issuer's key, and the live ones verify.
	fresh := keyOf(e.Token(t, "laptop"))
	f.drop()
	soon(t, "the second session trusts the issuer", func() bool { s := f.session(); return s.n == 2 && s.trusted != nil })
	got := f.sessionLines(2)
	if len(got) < 3 || !strings.HasPrefix(got[0], `{"op":"claim"`) || got[len(got)-1] != keysLine {
		t.Fatalf("the second session has:\n%s", strings.Join(got, "\n"))
	}
	for _, l := range got[1 : len(got)-1] {
		if !strings.HasPrefix(l, `{"op":"ended"`) {
			t.Errorf("before issuer-keys: %s", l)
		}
	}
	first := f.session().atKeys
	for what, k := range map[string]issued{"taken back": revoked, "replaced": replaced, "used": usedKey, "taken back after the join": marker} {
		if err := first.check(k.key, time.Now()); !errors.Is(err, errEnded) {
			t.Errorf("%s: when the new session first trusts the issuer, the key is not refused as ended: %v", what, err)
		}
		if err := f.check(k.key); !errors.Is(err, errEnded) {
			t.Errorf("%s: the new session does not refuse the key: %v", what, err)
		}
	}
	valid("the token that replaced one, after the restart", replacing)
	valid("a token made before the restart", fresh)

	// 6. The issuer's private key is in no line.
	priv := testkit.IssuerKey()
	var secrets []string
	for _, b := range [][]byte{priv.Seed(), priv} {
		secrets = append(secrets, base64.StdEncoding.EncodeToString(b), base64.RawStdEncoding.EncodeToString(b),
			base64.URLEncoding.EncodeToString(b), base64.RawURLEncoding.EncodeToString(b), hex.EncodeToString(b))
	}
	f.mu.Lock()
	lines := slices.Clone(f.lines)
	f.mu.Unlock()
	for _, l := range lines {
		for _, s := range secrets {
			if strings.Contains(l, s) {
				t.Fatalf("the issuer's private key is in a line: %s", l)
			}
		}
	}
}

// request sends a request to the service over the session that was granted last, as the entry does, and returns the
// stream with the answer.
func (f *entry) request(method, path string) net.Conn {
	f.t.Helper()
	f.mu.Lock()
	s := f.cur
	f.mu.Unlock()
	stream, err := s.ys.OpenStream()
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := fmt.Fprintf(stream, "%s %s HTTP/1.1\r\nHost: %s\r\n\r\n", method, path, entryHost); err != nil {
		f.t.Fatal(err)
	}
	return stream
}

// The session lives as long as an invitation for a machine outside, with the real publicingress client.
func TestTheSessionOfAnInvitation(t *testing.T) {
	e := testkit.Start(t)
	e.Clock.Set(time.Now().UTC().Truncate(time.Second))
	e.Sync(t, "laptop", "nas")
	e.Store.Extra = bytes.Repeat([]byte("x"), 4<<20) // more than what is on its way at once
	ctx := t.Context()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	issuer, err := newIssuer(ctx, e.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	e.Nodes.EndKey = issuer.End
	p := newTestPKI(t)
	f := startEntry(t, p)
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/x")
	t.Setenv(publicingress.EnvEndpointHost, entryHost)
	t.Setenv(publicingress.EnvEndpointPort, "8443")
	publicOptions = func(o *publicingress.Options) {
		o.Address, o.Roots, o.Workload = f.addr, p.pool, testWorkload{p.leaf(t, nil, "application:nodes-control")}
		o.ReleaseGrace = 10 * time.Millisecond
	}
	t.Cleanup(func() { publicOptions = func(*publicingress.Options) {} })
	serving, stop := context.WithCancel(ctx)
	entrance := newDoor(e.Nodes, quiet)
	done := servePublic(serving, entrance, server.Deps{Nodes: e.Nodes, Programs: e.Store, Log: quiet}, issuer, noToken{}, quiet)
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the registration did not end")
		}
	})
	invite := func(target string, session int) string {
		t.Helper()
		var release func()
		token, err := e.Nodes.Invite(ctx, target, false, time.Hour, nil, "a test", nil, func(_ context.Context, key string) error {
			release = entrance.Hold()
			soon(t, "the entry takes the key of the question", func() bool { return f.session().n == session && f.check(key) == nil })
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		release()
		return token.Token
	}
	over := func(session int) {
		t.Helper()
		f.mu.Lock()
		ys := f.sessions[session-1].ys
		f.mu.Unlock()
		soon(t, "the session is over", ys.IsClosed)
	}
	sessions := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.sessions)
	}

	// 1. Nothing is open, also with an invitation for a machine inside.
	inside := e.Token(t, "nas")
	time.Sleep(1500 * time.Millisecond)
	if n := sessions(); n != 0 {
		t.Fatalf("%d sessions without an invitation for outside", n)
	}

	// 2. The invitation opens a session, and keeps it.
	token := invite("laptop", 1)
	time.Sleep(2500 * time.Millisecond)
	if f.session().ys.IsClosed() || sessions() != 1 {
		t.Fatal("the invitation does not keep its session")
	}

	// 3. Taken back: the entry hears of the ended key and then of the release. A download under way gets its whole answer.
	download := f.request("GET", "/join/nodes-agent/linux-amd64")
	answer := bufio.NewReader(download)
	if status, err := answer.ReadString('\n'); err != nil || !strings.Contains(status, " 200 ") {
		t.Fatalf("%q %v", status, err)
	}
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop/join-token", nil, nil)
	released := func(session int) func() bool {
		return func() bool { return slices.Contains(f.sessionLines(session), `{"op":"release"}`) }
	}
	soon(t, "the release", released(1))
	lines := f.sessionLines(1)
	key, _ := downloadkey.FromToken(token, nodes.TokenPrefix)
	parsed, err := downloadkey.Parse(key)
	if err != nil {
		t.Fatal(err)
	}
	ended := slices.IndexFunc(lines, func(l string) bool {
		return strings.HasPrefix(l, `{"op":"ended"`) && strings.Contains(l, downloadkey.IDText(parsed.ID))
	})
	if ended < 0 || ended > slices.Index(lines, `{"op":"release"}`) {
		t.Errorf("the ended key comes too late:\n%s", strings.Join(lines, "\n"))
	}
	if f.session().ys.IsClosed() {
		t.Error("the session ends before the download does")
	}
	res, err := http.ReadResponse(bufio.NewReader(io.MultiReader(strings.NewReader("HTTP/1.1 200 OK\r\n"), answer)), nil)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(res.Body)
	if want, _ := e.Store.Get("linux-amd64"); err != nil || !bytes.Equal(content, want.Content) {
		t.Errorf("the download has %d bytes, %v", len(content), err)
	}
	over(1)

	// 4. A key that ended without a session is told before the issuer's keys of the next one.
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/nas/join-token", nil, nil)
	insideKey, _ := downloadkey.FromToken(inside, nodes.TokenPrefix)
	token = invite("laptop", 2)
	for what, k := range map[string]string{"of the session before": key, "without a session": insideKey} {
		if err := f.session().atKeys.check(k, time.Now()); !errors.Is(err, errEnded) {
			t.Errorf("a key that ended %s: %v", what, err)
		}
	}

	// 5. Used: the session lives for the 15 minutes of the key, and the entry hears of its end before the release.
	if _, err := e.Nodes.Join(ctx, token, nodes.Keys{Tunnel: testkit.Key("laptop"), Signing: testkit.SigningKey("laptop")}); err != nil {
		t.Fatal(err)
	}
	e.Clock.Add(nodes.UsedKeyLife - time.Second)
	time.Sleep(2500 * time.Millisecond)
	if released(2)() {
		t.Fatal("the session ends before the key of the used token")
	}
	e.Clock.Add(time.Second)
	soon(t, "the release after the use", released(2))
	key, _ = downloadkey.FromToken(token, nodes.TokenPrefix)
	if err := f.check(key); !errors.Is(err, errEnded) {
		t.Errorf("the key of the used token at the release: %v", err)
	}
	over(2)
	if n := sessions(); n != 2 {
		t.Errorf("%d sessions", n)
	}
}
