package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	_, script := fetch(t, e.URL+"/join/sh")
	rawSum := sha256.Sum256([]byte(script))
	sum := hex.EncodeToString(rawSum[:])
	invite := func(at, more string) (out struct{ Token, Line string }) {
		t.Helper()
		was := e.URL
		e.URL = at
		defer func() { e.URL = was }()
		e.Must(t, testkit.Admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop"`+more+`}`, &out)
		return out
	}
	for _, more := range []string{"", `,"outside":false`} {
		out := invite(e.URL, more)
		want := `(t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL https://nodes.example.org/join/sh/` + sum +
			` -o "$t" && printf '%s  %s\n' '` + sum + `' "$t" | sha256sum -c - && sudo env QITS_NODES_TOKEN='` + out.Token + `' sh "$t")`
		if out.Line != want {
			t.Errorf("got\n%s\nwant\n%s", out.Line, want)
		}
	}
	// The port 443 is left out everywhere, and the check before the invitation goes to the address without it.
	for _, port := range []struct{ of, named string }{{"443", ""}, {"8443", ":8443"}} {
		e.Outside.Port = port.of
		at := "https://nodes.public.example.org" + port.named
		out := invite(e.Serve(t, e.Nodes, nil), `,"outside":true`)
		key, _ := downloadkey.FromToken(out.Token, nodes.TokenPrefix)
		want := `(t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL -H 'Qits-Key: ` + key + `' ` + at + `/join/sh/` + sum +
			` -o "$t" && printf '%s  %s\n' '` + sum + `' "$t" | sha256sum -c - && sudo env QITS_NODES_TOKEN='` + out.Token + `' QITS_NODES_URL='` + at + `'` +
			` QITS_NODES_AUDIENCE='nodes-control.example.org' QITS_NODES_FILES='` + at + `/join' sh "$t")`
		if len(key) != downloadkey.KeyLen || out.Line != want {
			t.Errorf("%s:\ngot\n%s\nwant\n%s", port.of, out.Line, want)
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
	// Without a loaded agent release, CreateJoinToken answers 503 unavailable with Retry-After: 60.
	e.Store.Release("")
	for _, more := range []string{"", `,"outside":true`} {
		status, hdr, body := e.Call(t, testkit.Admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop"`+more+`}`)
		if status != http.StatusServiceUnavailable || hdr.Get("Retry-After") != "60" || !strings.Contains(string(body), `"unavailable"`) {
			t.Errorf("without release (%s): %d %s %s", more, status, hdr.Get("Retry-After"), body)
		}
	}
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
	sum := strings.Repeat("a", 64)
	want := `(t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL https://nodes.public.example.org:8443/join/sh/` + sum + ` -o "$t" && `
	if line := server.JoinLine(d, token, sum, true); !strings.HasPrefix(line, want) {
		t.Errorf("got\n%s\nwant prefix\n%s", line, want)
	}
}

// Running the generated one-liner in sh verifies the script's SHA-256 before sudo, removes its temp file on both
// success and failure, and does not alter the caller's EXIT trap.
func TestTheLineRunsInSh(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	var out struct{ Token, Line string }
	e.Must(t, testkit.Admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop"}`, &out)
	_, script := fetch(t, e.URL+"/join/sh")

	run := func(t *testing.T, served string, curlExit int) (string, error, bool) {
		t.Helper()
		dir := t.TempDir()
		tmp := filepath.Join(dir, "tmp")
		if err := os.Mkdir(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		servedFile := filepath.Join(dir, "served.sh")
		if err := os.WriteFile(servedFile, []byte(served), 0o600); err != nil {
			t.Fatal(err)
		}
		sudoMarker := filepath.Join(dir, "sudo-ran")
		stub := func(name, body string) {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		stub("curl", `out=
while [ $# -gt 0 ]; do
  if [ "$1" = -o ]; then out="$2"; shift; fi
  shift
done
if [ "$CURL_EXIT" != 0 ]; then exit "$CURL_EXIT"; fi
cat "$SERVED_FILE" > "$out"`)
		stub("sudo", `echo "ran:$*" > "$SUDO_MARKER"`)

		// Run inside a parent shell that sets its own EXIT trap; the subshell must not overwrite it.
		parentTrap := filepath.Join(dir, "parent-trap")
		cmd := exec.Command("sh", "-c", `trap 'echo kept > "$PARENT_TRAP"' EXIT; `+out.Line)
		cmd.Env = []string{
			"PATH=" + dir + ":" + os.Getenv("PATH"),
			"TMPDIR=" + tmp,
			"SERVED_FILE=" + servedFile,
			"SUDO_MARKER=" + sudoMarker,
			"PARENT_TRAP=" + parentTrap,
			"CURL_EXIT=" + string(rune('0'+curlExit)),
		}
		combined, err := cmd.CombinedOutput()
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("temp files left behind: %v", left)
		}
		if trapOut, _ := os.ReadFile(parentTrap); strings.TrimSpace(string(trapOut)) != "kept" {
			t.Errorf("caller EXIT trap was altered: %q", trapOut)
		}
		_, sudoErr := os.Stat(sudoMarker)
		return string(combined), err, sudoErr == nil
	}

	t.Run("unchanged script runs sudo", func(t *testing.T) {
		combined, err, ran := run(t, script, 0)
		if err != nil || !ran {
			t.Errorf("err=%v ran=%v out=%s", err, ran, combined)
		}
	})
	t.Run("tampered script is refused before sudo", func(t *testing.T) {
		combined, err, ran := run(t, script+"\necho pwned\n", 0)
		if err == nil || ran {
			t.Errorf("tampered script should fail before sudo: err=%v ran=%v out=%s", err, ran, combined)
		}
	})
	t.Run("curl failure skips sudo and cleans up", func(t *testing.T) {
		combined, err, ran := run(t, script, 1)
		if err == nil || ran {
			t.Errorf("curl failure should fail before sudo: err=%v ran=%v out=%s", err, ran, combined)
		}
	})
}
