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
		{join, 0, join + "/join does not lead to this service (connection refused)"},
		{join, http.StatusNotFound, "(the answer is 404)"}, // of the ingress: it has no code
		{join, http.StatusServiceUnavailable, "(the answer is 503)"},
	} {
		e.Outside.Fail(c.host, c.status)
		refused(e.URL, c.says)
		invite(e.URL, "")
		e.Outside.Fail(c.host, http.StatusOK)
	}
	e.Outside.None = true
	closed := e.Serve(t, e.Nodes, nil)
	refused(closed, "this service has no public address")
	invite(closed, "")

	// A refusal leaves the earlier token.
	token := invite(e.URL, "").Token
	refused(closed, "")
	e.Must(t, "", "POST", "/join", testkit.JoinBody(token, "laptop"), nil)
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
