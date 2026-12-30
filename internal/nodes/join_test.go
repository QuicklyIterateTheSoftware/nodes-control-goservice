package nodes_test

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

// Until when a machine outside may need the public address.
func TestOutsideUntil(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas", "box", "spare")
	ctx := t.Context()
	is := func(when string, want time.Time) {
		t.Helper()
		if got, err := e.Nodes.OutsideUntil(ctx); err != nil || !got.Equal(want) {
			t.Errorf("%s: until %s, %v, want %s", when, got, err, want)
		}
	}
	opened := func(context.Context, string) error { return nil }
	invite := func(target string, ttl time.Duration, open func(context.Context, string) error) string {
		t.Helper()
		token, err := e.Nodes.Invite(ctx, target, false, ttl, nil, "a test", nil, open)
		if err != nil {
			t.Fatal(err)
		}
		return token.Token
	}
	join := func(target, token string) {
		t.Helper()
		if _, err := e.Nodes.Join(ctx, token, keysOf(target)); err != nil {
			t.Fatal(err)
		}
	}
	var none time.Time
	start := e.Clock.Now()
	is("without an invitation", none)
	invite("laptop", time.Hour, nil)
	is("with one for inside", none)

	invite("laptop", time.Hour, opened)
	is("replaced by one for outside", start.Add(time.Hour))
	invite("nas", 2*time.Hour, opened)
	invite("box", 10*time.Minute, opened)
	is("of three, the last", start.Add(2*time.Hour))
	invite("nas", 3*time.Hour, nil)
	is("replaced by one for inside", start.Add(time.Hour))
	if _, err := e.Nodes.Uninvite(ctx, "laptop", "a test"); err != nil {
		t.Fatal(err)
	}
	is("taken back", start.Add(10*time.Minute))
	e.Clock.Add(11 * time.Minute)
	is("expired, which is in the past", start.Add(10*time.Minute))

	used := e.Clock.Now()
	token := invite("laptop", time.Hour, opened)
	join("laptop", token)
	is("used", used.Add(nodes.UsedKeyLife))
	e.Clock.Add(time.Minute)
	join("laptop", token) // again: its answer was lost
	is("used twice", used.Add(nodes.UsedKeyLife))
	if _, err := e.Nodes.Remove(ctx, "laptop", "a test"); err != nil {
		t.Fatal(err)
	}
	is("its node removed", start.Add(10*time.Minute))
	short := e.Clock.Now()
	join("spare", invite("spare", nodes.MinTTL, opened))
	is("used, and the token ends sooner", short.Add(nodes.MinTTL))

	// Of a version before, which did not say.
	e.Token(t, "nas")
	e.Exec(t, "UPDATE join_token SET outside = NULL WHERE node_id = $1", testkit.ID(2))
	is("of a version before", short.Add(nodes.DefaultTTL))
}

// ticking moves on with every look, as a real clock does.
type ticking struct{ *testkit.Clock }

func (c ticking) Now() time.Time {
	c.Add(time.Millisecond)
	return c.Clock.Now()
}

// When the public address is not needed any more after a join, the key has ended too: TellEnded, which comes before the
// end of the session, finds it.
func TestTheKeyEndsNoLaterThanTheNeedForThePublicAddress(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	ctx := t.Context()
	var ended []string
	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain,
		Now: ticking{e.Clock}.Now, Random: e.Random, Log: e.Nodes.Log, EndKey: func(id string, _ time.Time) { ended = append(ended, id) }})
	token, err := other.Invite(ctx, "laptop", false, time.Hour, nil, "a test", nil, func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Join(ctx, token.Token, keysOf("laptop")); err != nil {
		t.Fatal(err)
	}
	until, err := other.OutsideUntil(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.Clock.Set(until.Add(-time.Millisecond)) // TellEnded reads the clock at until
	if err := other.TellEnded(ctx); err != nil || len(ended) != 1 {
		t.Errorf("at %s the ended keys are %v, %v", until, ended, err)
	}
}

// The question whether the public address is open comes after all checks and before any change. Its key is of no token.
func TestTheQuestionOfAnInvitation(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	ctx := t.Context()
	earlier := e.Token(t, "laptop")
	asked := 0
	closed := errors.New("it is closed")
	low := int32(1)
	open := func(_ context.Context, key string) error {
		asked++
		parsed, err := downloadkey.Parse(key)
		if err != nil || !parsed.Verify(testkit.IssuerKey().Public().(ed25519.PublicKey)) || !parsed.Expiry.Equal(e.Clock.Now().Add(time.Minute)) {
			t.Errorf("the key is %q, %v", key, err)
		}
		return closed
	}
	for what, call := range map[string]struct {
		target string
		ttl    time.Duration
		memory *int32
	}{"no such target": {"nowhere", time.Hour, nil}, "a wrong lifetime": {"laptop", time.Second, nil}, "a wrong limit": {"laptop", time.Hour, &low}, "no target": {"", time.Hour, nil}} {
		if _, err := e.Nodes.Invite(ctx, call.target, false, call.ttl, call.memory, "a test", nil, open); err == nil || errors.Is(err, closed) || asked != 0 {
			t.Errorf("%s: %v, asked %d times", what, err, asked)
		}
	}
	if _, err := e.Nodes.Invite(ctx, "laptop", false, time.Hour, nil, "a test", nil, open); !errors.Is(err, closed) || asked != 1 {
		t.Errorf("%v, asked %d times", err, asked)
	}
	if ended := e.Ended.Take(); len(ended) != 0 {
		t.Errorf("ended: %v", ended)
	}
	if _, err := e.Nodes.Join(ctx, earlier, keysOf("laptop")); err != nil {
		t.Errorf("the earlier token: %v", err)
	}
}

// Stored join scripts stay while an active or recently-used token references them (or during the grace window), and
// CleanUp prunes unreferenced ones afterward.
func TestJoinScriptPruning(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas")
	ctx := t.Context()
	sha1 := "1111111111111111111111111111111111111111111111111111111111111111"
	sha2 := "2222222222222222222222222222222222222222222222222222222222222222"
	s1 := &nodes.JoinScript{SHA256: sha1, AgentVersion: "2026.1224.1", Script: "#!/bin/sh\necho v1\n"}
	s2 := &nodes.JoinScript{SHA256: sha2, AgentVersion: "2026.1224.2", Script: "#!/bin/sh\necho v2\n"}

	tok1, err := e.Nodes.Invite(ctx, "laptop", false, 2*time.Hour, nil, "a test", s1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Nodes.Invite(ctx, "nas", false, 2*time.Hour, nil, "a test", s2, nil); err != nil {
		t.Fatal(err)
	}

	got, ok, err := e.Nodes.JoinScript(ctx, sha1)
	if err != nil || !ok || got != s1.Script {
		t.Fatalf("JoinScript(sha1) = %q, %v, %v", got, ok, err)
	}
	if has, err := e.Nodes.HasJoinScriptAgentVersion(ctx, "2026.1224.1"); err != nil || !has {
		t.Fatalf("HasJoinScriptAgentVersion(v1) = %v, %v", has, err)
	}

	// Revoke nas immediately: s2 is still within its 1h grace window, so CleanUp keeps it.
	if _, err := e.Nodes.Uninvite(ctx, "nas", "a test"); err != nil {
		t.Fatal(err)
	}
	e.Clock.Add(30 * time.Minute)
	if err := e.Nodes.CleanUp(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Nodes.JoinScript(ctx, sha2); err != nil || !ok {
		t.Errorf("s2 pruned before grace window: ok=%v err=%v", ok, err)
	}

	// Past grace window: s2 is pruned; s1 is still referenced by active tok1 so it stays.
	e.Clock.Add(31 * time.Minute)
	if err := e.Nodes.CleanUp(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Nodes.JoinScript(ctx, sha2); err != nil || ok {
		t.Errorf("s2 not pruned after grace window: ok=%v err=%v", ok, err)
	}
	if has, err := e.Nodes.HasJoinScriptAgentVersion(ctx, "2026.1224.2"); err != nil || has {
		t.Errorf("HasJoinScriptAgentVersion(v2) = %v, %v; want false", has, err)
	}
	if _, ok, err := e.Nodes.JoinScript(ctx, sha1); err != nil || !ok {
		t.Errorf("s1 pruned while tok1 is active: ok=%v err=%v", ok, err)
	}

	// Use tok1: s1 stays during UsedKeyLife (15m), then is pruned once past UsedKeyLife.
	if _, err := e.Nodes.Join(ctx, tok1.Token, keysOf("laptop")); err != nil {
		t.Fatal(err)
	}
	e.Clock.Add(10 * time.Minute)
	if err := e.Nodes.CleanUp(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Nodes.JoinScript(ctx, sha1); err != nil || !ok {
		t.Errorf("s1 pruned during UsedKeyLife: ok=%v err=%v", ok, err)
	}
	e.Clock.Add(10 * time.Minute)
	if err := e.Nodes.CleanUp(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Nodes.JoinScript(ctx, sha1); err != nil || ok {
		t.Errorf("s1 not pruned after UsedKeyLife: ok=%v err=%v", ok, err)
	}
}
