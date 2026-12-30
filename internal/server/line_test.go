package server_test

import (
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

// The line names the private addresses, and for a machine outside the public ones, once a machine can join there.
func TestTheLine(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	invite := func(at, more string) (out struct{ Token, Line string }) {
		t.Helper()
		was := e.URL
		e.URL = at
		defer func() { e.URL = was }()
		e.Must(t, testkit.Admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop"`+more+`}`, &out)
		return out
	}
	const start = "curl --proto '=https' -fsSL https://"
	for _, more := range []string{"", `,"outside":false`} {
		if out := invite(e.URL, more); out.Line != start+"nodes.example.org/join/sh | sudo env QITS_NODES_TOKEN='"+out.Token+"' sh" {
			t.Error(out.Line)
		}
	}
	// The port 443 is left out everywhere, and the check before the invitation goes to the address without it.
	for _, port := range []struct{ of, named string }{{"443", ""}, {"8443", ":8443"}} {
		e.Outside.Port = port.of
		at := "https://nodes.public.example.org" + port.named
		out := invite(e.Serve(t, e.Nodes, nil), `,"outside":true`)
		key, _ := downloadkey.FromToken(out.Token, nodes.TokenPrefix)
		if len(key) != downloadkey.KeyLen || out.Line != "curl --proto '=https' -fsSL -H 'Qits-Key: "+key+"' "+at+"/join/sh"+
			" | sudo env QITS_NODES_TOKEN='"+out.Token+"' QITS_NODES_URL='"+at+"'"+
			" QITS_NODES_AUDIENCE='nodes-control.example.org' QITS_NODES_FILES='"+at+"/join' sh" {
			t.Error(port.of, out.Line)
		}
	}
	e.Outside.Port = ""
	e.Serve(t, e.Nodes, nil) // the public host is at 8443 again, as e.URL has it

	refused := func(at, says string) {
		t.Helper()
		was := e.URL
		e.URL = at
		defer func() { e.URL = was }()
		status, _, body := e.Call(t, testkit.Admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop","outside":true}`)
		if status != 409 || !strings.Contains(string(body), `"outside-unavailable"`) || !strings.Contains(string(body), says) || strings.Contains(string(body), "qits_node_") {
			t.Errorf("%d %s, want %q", status, body, says)
		}
	}
	const join = "nodes.public.example.org:8443"
	for _, c := range []struct {
		host   string
		status int
		says   string
	}{
		{join, 0, join + "/join did not open within 15 seconds (connection refused). No token was made. Without `outside`"},
		{join, http.StatusNotFound, "(the answer is 404)"}, // of the ingress: it has no code
		{join, http.StatusServiceUnavailable, "(the answer is 503)"},
	} {
		e.Outside.Fail(c.host, c.status)
		refused(e.URL, c.says)
		invite(e.URL, "")
		e.Outside.Fail(c.host, http.StatusOK)
	}
	// The join answers, and the script does not.
	e.Store.Release("")
	refused(e.URL, "(the join script: the answer is 503)")
	e.Store.Release(testkit.AgentVersion)
	e.Outside.None = true
	closed := e.Serve(t, e.Nodes, nil)
	refused(closed, "this service has no public address")
	invite(closed, "")

	// A refusal leaves the earlier token, and makes none.
	token := invite(e.URL, "").Token
	stored := func() (hash string) {
		t.Helper()
		if err := e.Pool.QueryRow(t.Context(), "SELECT string_agg(encode(token_hash, 'hex'), ' ') FROM join_token").Scan(&hash); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	before := stored()
	refused(closed, "")
	e.Outside.Fail(join, http.StatusNotFound)
	refused(e.URL, "")
	e.Outside.Fail(join, http.StatusOK)
	if after := stored(); after != before {
		t.Errorf("the tokens were %s and are %s", before, after)
	}
	e.Must(t, "", "POST", "/join", testkit.JoinBody(token, "laptop"), nil)
}

// The public address is held open from the first question until the token is stored, and only for a machine outside whose
// request is right.
func TestTheHoldOfAnInvitation(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	seen := func(what string, taken int, asks bool) {
		t.Helper()
		holds, asked := e.Outside.Seen()
		if holds.Taken != taken || holds.Open != 0 || asked > 0 != asks {
			t.Errorf("%s: %+v, %d questions", what, holds, asked)
		}
	}
	const tokens = "/nodes/api/join-tokens"
	e.Must(t, testkit.Admin, "POST", tokens, `{"target":"laptop"}`, nil)
	e.Refused(t, 404, "unknown-node", testkit.Admin, "POST", tokens, `{"target":"nowhere","outside":true}`)
	e.Refused(t, 400, "invalid-request", testkit.Admin, "POST", tokens, `{"target":"laptop","outside":true,"ttlMinutes":1}`)
	seen("one for inside, and wrong ones", 0, false)
	e.Must(t, testkit.Admin, "POST", tokens, `{"target":"laptop","outside":true}`, nil)
	seen("one for outside", 1, true)
	e.Outside.Fail("nodes.public.example.org:8443", http.StatusServiceUnavailable)
	e.Refused(t, 409, "outside-unavailable", testkit.Admin, "POST", tokens, `{"target":"laptop","outside":true}`)
	seen("one that is refused", 2, true)
	e.Refused(t, 404, "unknown-node", testkit.Admin, "POST", tokens, `{"target":"nowhere","outside":true}`)
	seen("a wrong target while the address is closed", 2, true)
}

// A token of before has no download key, and its line sends none.
func TestTheLineOfATokenOfBefore(t *testing.T) {
	e := testkit.Start(t)
	d := server.Deps{Nodes: e.Nodes, Outside: server.NewOutside("nodes.public."+testkit.Domain, "8443")}
	token := nodes.TokenPrefix + strings.Repeat("A", 43) + "." + strings.Repeat("B", 43)
	if line := server.JoinLine(d, token, true); !strings.HasPrefix(line, "curl --proto '=https' -fsSL https://nodes.public.example.org:8443/join/sh | ") {
		t.Error(line)
	}
}
