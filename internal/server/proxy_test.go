package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// The proxy is off until an admin switches it on for one node, whose agent hears of it at once.
func TestTheProxyOfANode(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	path := "/nodes/api/nodes/alpha/proxy"
	view := func() (out struct{ Proxy *bool }) {
		e.Must(t, testkit.Admin, "GET", "/nodes/api/nodes/alpha", nil, &out)
		return out
	}
	list := func(m *machine) bool { _, raw := m.peers(t); return strings.Contains(raw, `"proxy":true`) }
	if v := view(); v.Proxy == nil || *v.Proxy || list(alpha) {
		t.Error("it is on from the start")
	}
	if _, raw := alpha.peers(t); strings.Contains(raw, "proxy") {
		t.Error("an agent hears of a proxy that is off")
	}
	for _, caller := range []string{ann, "qits:agent", ""} {
		if status, _, _ := e.Call(t, caller, "PUT", path, map[string]any{"state": "on"}); status != 403 && (caller != "" || status != 401) {
			t.Errorf("%q may switch it: %d", caller, status)
		}
	}
	tag := func() string {
		_, header, _ := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, alpha.headers(t)...)
		return header.Get("ETag")
	}
	before := tag()
	e.Must(t, testkit.Admin, "PUT", path, map[string]any{"state": "on"}, nil)
	on := tag()
	if v := view(); !*v.Proxy || !list(alpha) || list(beta) || on == before {
		t.Error("it is not on at alpha, or not only there")
	}
	e.Must(t, testkit.Admin, "PUT", path, map[string]any{"state": "on"}, nil)
	if tag() != on {
		t.Error("the same setting is a new list")
	}
	for _, wrong := range []any{`{"state":"maybe"}`, `{}`, `{"on":true}`, `{"state":true}`} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", path, wrong)
	}
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", "/nodes/api/nodes/nowhere/proxy", map[string]any{"state": "on"})
	e.Must(t, testkit.Admin, "PUT", path, map[string]any{"state": "off"}, nil)
	if v := view(); *v.Proxy || list(alpha) {
		t.Error("it stays on")
	}

	// A removed machine takes the setting with it.
	e.Must(t, testkit.Admin, "PUT", path, map[string]any{"state": "on"}, nil)
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	if v := view(); *v.Proxy {
		t.Error("the next machine of this name has it")
	}
}

// Whoever switched the proxy on sees at the node whether it serves, and why not: the port can be the companion's.
func TestANodeSaysHowItsProxyDoes(t *testing.T) {
	e, alpha, _, _ := sharing(t)
	report := func(proxy any) {
		t.Helper()
		body := testkit.ReportBody(27812, nil)
		if proxy != nil {
			body["proxy"] = proxy
		}
		e.Must(t, "", "PUT", "/nodes/api/agent/report", body, nil, alpha.headers(t)...)
	}
	sees := func(want string) {
		t.Helper()
		var node struct{ Report map[string]json.RawMessage }
		if e.Must(t, testkit.Admin, "GET", "/nodes/api/nodes/alpha", nil, &node); string(node.Report["proxy"]) != want {
			t.Errorf("%s, not %s", node.Report["proxy"], want)
		}
	}
	report(nil) // off, or an agent from before this
	sees("null")
	e.Quiet(t)
	report(map[string]any{"problem": "address already\nin use"})
	sees(`{"problem":"address already in use"}`)
	if got := told(t, e); fmt.Sprint(got) != "[1 report]" {
		t.Errorf("the page does not hear of it: %q", got)
	}
	e.Quiet(t)
	report(map[string]any{"problem": nil})
	sees(`{"problem":null}`)
	if got := told(t, e); fmt.Sprint(got) != "[1 report]" {
		t.Errorf("the page does not hear that it serves: %q", got)
	}
	e.Quiet(t)
	report(map[string]any{"problem": nil})
	if got := told(t, e); len(got) != 0 {
		t.Errorf("the same report is news: %q", got)
	}
	report(nil)
	sees("null")
}
