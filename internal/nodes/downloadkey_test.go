package nodes_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

// keyOf is the download key of a join token, read back.
func keyOf(t *testing.T, token string) (string, downloadkey.Parsed) {
	t.Helper()
	key, ok := downloadkey.FromToken(token, nodes.TokenPrefix)
	if !ok {
		t.Fatalf("no download key in %s", token)
	}
	parsed, err := downloadkey.Parse(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, parsed
}

func keysOf(name string) nodes.Keys {
	return nodes.Keys{Tunnel: testkit.Key(name), Signing: testkit.SigningKey(name)}
}

// A join token carries a download key of the service's issuer key, which lives as long as the token and lets nobody
// join alone. Tokens of before, without one, still work.
func TestTheDownloadKeyOfAToken(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas", "box")
	ctx := t.Context()
	token := e.Token(t, "laptop")
	key, parsed := keyOf(t, token)
	issuer, err := e.Nodes.IssuerKey(ctx)
	if err != nil || !issuer.Equal(testkit.IssuerKey().Public()) {
		t.Fatalf("the issuer key is another one: %v", err)
	}
	if !parsed.Verify(issuer) || !parsed.Expiry.Equal(e.Clock.Now().Add(nodes.DefaultTTL)) {
		t.Errorf("the key is not the issuer's, or ends at %s", parsed.Expiry)
	}
	var id string
	var expires time.Time
	if err := e.Pool.QueryRow(ctx, "SELECT key_id, key_expires_at FROM join_token WHERE node_id = $1", testkit.ID(1)).Scan(&id, &expires); err != nil ||
		id != downloadkey.IDText(parsed.ID) || !expires.Equal(parsed.Expiry) {
		t.Errorf("stored %s %s, %v", id, expires, err)
	}

	service := testkit.ServiceKey(token)
	for _, alone := range []string{nodes.TokenPrefix + key, nodes.TokenPrefix + key + "~", nodes.TokenPrefix + key + "." + service,
		nodes.TokenPrefix + key + "~." + service, key} {
		if _, err := e.Nodes.Join(ctx, alone, keysOf("laptop")); !errors.Is(err, nodes.ErrTokenRefused) {
			t.Errorf("the key alone joins: %v", err)
		}
	}
	for _, whole := range []string{token, strings.TrimSuffix(token, "."+service), testkit.Secret(token)} {
		if _, err := e.Nodes.Join(ctx, whole, keysOf("laptop")); err != nil { // the same join again, for all but the first
			t.Errorf("%s: %v", whole, err)
		}
	}

	// A token of before: the prefix and the secret, without a download key.
	secret := nodes.TokenPrefix + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	e.Token(t, "nas")
	e.Exec(t, "UPDATE join_token SET token_hash = sha256($1::bytea), key_id = NULL, key_expires_at = NULL WHERE node_id = $2", []byte(secret), testkit.ID(2))
	if _, err := e.Nodes.Join(ctx, secret+"."+service, keysOf("nas")); err != nil {
		t.Errorf("a token of before: %v", err)
	}
	if ended := e.Ended.Take(); len(ended) != 0 {
		t.Errorf("ended: %v", ended)
	}
}

// The key of a used token works on for a while; that of a token which is replaced or taken back, or whose node goes, ends
// at once. The public ingress hears of each, and the list of the ended ones has it until the key expires.
func TestADownloadKeyEnds(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas", "box", "spare", "gone")
	ctx := t.Context()
	idOf := func(token string) string {
		_, parsed := keyOf(t, token)
		return downloadkey.IDText(parsed.ID)
	}
	listed := func() []string {
		t.Helper()
		keys, err := e.Nodes.EndedKeys(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, k := range keys {
			ids = append(ids, k.ID)
		}
		return ids
	}
	tell := func() map[string]time.Time {
		t.Helper()
		if err := e.Nodes.TellEnded(ctx); err != nil {
			t.Fatal(err)
		}
		return e.Ended.Take()
	}
	expiry := e.Clock.Now().Add(nodes.DefaultTTL)

	used := e.Token(t, "laptop")
	if _, err := e.Nodes.Join(ctx, used, keysOf("laptop")); err != nil {
		t.Fatal(err)
	}
	if ended := tell(); len(ended) != 0 || len(listed()) != 0 {
		t.Errorf("right after the join: %v %v", ended, listed())
	}
	e.Clock.Add(nodes.UsedKeyLife - time.Second)
	if _, err := e.Nodes.Join(ctx, used, keysOf("laptop")); err != nil { // its answer was lost
		t.Fatal(err)
	}
	if ended := tell(); len(ended) != 0 {
		t.Errorf("before its end: %v", ended)
	}
	e.Clock.Add(time.Second)
	if ended := tell(); len(ended) != 1 || !ended[idOf(used)].Equal(expiry) || !slices.Equal(listed(), []string{idOf(used)}) {
		t.Errorf("after %s: %v %v", nodes.UsedKeyLife, ended, listed())
	}
	if ended := tell(); len(ended) != 0 {
		t.Errorf("told again: %v", ended)
	}

	now := func(what, token string, do func()) {
		t.Helper()
		do()
		id := idOf(token)
		if ended := e.Ended.Take(); len(ended) != 1 || ended[id].IsZero() || !slices.Contains(listed(), id) {
			t.Errorf("%s: %v %v", what, ended, listed())
		}
	}
	replaced := e.Token(t, "nas")
	now("replaced", replaced, func() { e.Token(t, "nas") })
	taken := e.Token(t, "box")
	now("taken back", taken, func() { e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/box/join-token", nil, nil) })
	removed := e.Token(t, "spare")
	now("removed", removed, func() {
		if _, err := e.Nodes.Remove(ctx, "spare", "a test"); err != nil {
			t.Fatal(err)
		}
	})
	deleted := e.Token(t, "gone")
	now("deleted with its target", deleted, func() {
		if err := e.Nodes.TargetDeleted(ctx, testkit.ID(5)); err != nil {
			t.Fatal(err)
		}
	})
	used = e.Token(t, "laptop") // a used one, replaced before its end
	if _, err := e.Nodes.Join(ctx, used, keysOf("laptop")); err != nil {
		t.Fatal(err)
	}
	now("used and replaced", used, func() { e.Token(t, "laptop") })

	e.Clock.Add(2 * nodes.DefaultTTL)
	tell()
	var left int
	if err := e.Pool.QueryRow(ctx, "SELECT count(*) FROM ended_download_key").Scan(&left); err != nil || left != 0 || len(listed()) != 0 {
		t.Errorf("%d are left after their expiry, %v", left, err)
	}
}

// The issuer key is made once, and stays.
func TestTheIssuerKeyStays(t *testing.T) {
	e := testkit.Start(t)
	e.Exec(t, "DELETE FROM download_key")
	ctx := t.Context()
	first, err := e.Nodes.IssuerKey(ctx)
	if err != nil || len(first) != ed25519.PublicKeySize {
		t.Fatal(err)
	}
	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain,
		Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log})
	if again, err := other.IssuerKey(ctx); err != nil || !again.Equal(first) {
		t.Errorf("another task has another key: %v", err)
	}
	var seed []byte
	if err := e.Pool.QueryRow(ctx, "SELECT seed FROM download_key").Scan(&seed); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{base64.StdEncoding.EncodeToString(seed), base64.RawURLEncoding.EncodeToString(seed), hex.EncodeToString(seed)} {
		if strings.Contains(e.Log.String(), text) {
			t.Error("the issuer key is in the log")
		}
	}
	const keyMsg = "a new key signs the download keys: those of join tokens from before do not work any more"
	var sawInfo, sawWarn bool
	for _, entry := range logEntries(t, e.Log.String()) {
		if entry.Msg != keyMsg {
			continue
		}
		switch entry.Level {
		case "INFO":
			sawInfo = true
		case "WARN":
			sawWarn = true
		}
	}
	if !sawInfo || sawWarn {
		t.Errorf("new download key log: sawInfo=%v sawWarn=%v", sawInfo, sawWarn)
	}
}
