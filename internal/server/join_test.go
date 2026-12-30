package server_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func fetch(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

// The script runs with stand-ins for root, the terminal and the program's folder: it downloads, checks and starts it.
func TestTheJoinScript(t *testing.T) {
	e := testkit.Start(t)
	res, script := fetch(t, e.URL+"/join/sh")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/x-shellscript; charset=utf-8" || strings.Contains(script, "{{") {
		t.Fatalf("%d %s\n%s", res.StatusCode, res.Header, script)
	}
	host := "https://nodes." + testkit.Domain
	if !strings.Contains(script, "url='"+host+"'\n    audience='nodes-control."+testkit.Domain+"'\n") {
		t.Error("the script names another service")
	}
	_, program := fetch(t, e.URL+"/join/nodes-agent/linux-amd64")

	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(program)))
	if !strings.Contains(script, "sum='"+sum+"'") {
		t.Error("the script has not the checksum of the program that is served")
	}

	const secret = "qits_node_a-secret.with/a+key="
	run := func(name, script, fetched string, env ...string) (string, error) {
		dir := t.TempDir()
		stub := func(file, content string) {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("#!/bin/sh\n"+content+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		stub("curl", `echo "curl: $* ${QITS_NODES_TOKEN:-}" >> '`+dir+`/calls'
case "$*" in *'-H @-'*) echo "header: $(cat)" >> '`+dir+`/calls' ;; esac
while [ $# -gt 1 ]; do shift; done
printf '%s' '`+fetched+`' > "$1"`)
		stub("id", "echo 0")
		stub("uname", `[ "$1" = -m ] && echo x86_64 || echo Linux`)
		stub("started", `echo "started: $*"; case "${QITS_NODES_TOKEN:-}" in qits_node_*'`+strings.TrimPrefix(secret, "qits_node_")+`') echo "with the token" ;; esac; exit 0`)
		bin := filepath.Join(dir, "bin")
		script = strings.NewReplacer("/usr/local/bin", bin, "/dev/tty", filepath.Join(dir, "tty"), `"$file" join`, filepath.Join(dir, "started")+" join").Replace(script)
		if name != "no terminal" {
			_ = os.WriteFile(filepath.Join(dir, "tty"), nil, 0o600)
		}
		cmd := exec.Command("sh")
		cmd.Stdin, cmd.Env = strings.NewReader(script), append(env, "PATH="+dir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if left, _ := os.ReadDir(bin); len(left) != 0 {
			t.Errorf("%s: %d files are left", name, len(left))
		}
		calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
		if strings.Contains(string(out)+string(calls), "a-secret") {
			t.Errorf("%s: the token is shown: %s %s", name, out, calls)
		}
		return string(out) + string(calls), err
	}
	with := "QITS_NODES_TOKEN=" + secret
	if out, err := run("another file", script, program+"x", with); err == nil || strings.Contains(out, "started") || !strings.Contains(out, "Nothing was changed") {
		t.Errorf("a file with another checksum: %v %s", err, out)
	}
	if out, err := run("no token", script, program); err != nil || !strings.Contains(out, "started: join --url "+host) || strings.Contains(out, "with the token") {
		t.Errorf("%v %s", err, out)
	}
	if out, err := run("no terminal", script, program, with); err != nil || !strings.Contains(out, "started: join --url "+host+" --audience nodes-control."+testkit.Domain+"\nwith the token") {
		t.Errorf("%v %s", err, out)
	}
	if out, err := run("no terminal", script, program); err == nil || strings.Contains(out, "curl") || !strings.Contains(out, "qits nodes invite") {
		t.Errorf("neither a token nor a terminal: %v %s", err, out)
	}
	if out, err := run("a strange token", script, program, with+"; reboot"); err == nil || strings.Contains(out, "curl") {
		t.Errorf("%v %s", err, out)
	}
	for cut := 1; cut < len(script)-2; cut += 97 { // a download that ends early
		if out, _ := run("cut", script[:cut], program, with); strings.Contains(out, "started") || strings.Contains(out, "Downloading") {
			t.Fatalf("cut after %d bytes it runs: %s", cut, out)
		}
	}

	// The plain file, in which the release fills in only the version and the checksums.
	raw, err := os.ReadFile("join.sh")
	if err != nil {
		t.Fatal(err)
	}
	plain := strings.NewReplacer("{{VERSION}}", "2026.1224.1", "{{SHA256_AMD64}}", sum, "{{SHA256_ARM64}}", sum).Replace(string(raw))
	if out, err := run("plain", plain, program, with, "QITS_NODES_URL=https://nodes.example.net", "QITS_NODES_FILES=https://files.example.net/x"); err != nil ||
		!strings.Contains(out, "started: join --url https://nodes.example.net --audience \nwith") || !strings.Contains(out, "https://files.example.net/x/nodes-agent-linux-amd64/2026.1224.1 ") ||
		strings.Contains(out, "header") {
		t.Errorf("%v %s", err, out)
	}
	// A token with a download key: the agent comes from the public host of the service, which wants the key. It goes
	// to curl on its input, and not in its command line.
	const key = "qk1.a-kid.a-payload.a-signature"
	keyed := "QITS_NODES_TOKEN=qits_node_" + key + "~" + strings.TrimPrefix(secret, "qits_node_")
	for _, public := range []string{"https://nodes.public.example.net", "https://nodes.public.example.net:8443"} {
		for name, s := range map[string]string{"plain": plain, "served": script} {
			ver := testkit.AgentVersion
			if name == "plain" {
				ver = "2026.1224.1"
			}
			out, err := run(name, s, program, keyed, "QITS_NODES_URL="+public, "QITS_NODES_FILES="+public+"/join")
			if err != nil || !strings.Contains(out, "started: join --url "+public+" --audience ") || !strings.Contains(out, "with the token") ||
				!strings.Contains(out, " -H @- "+public+"/join/nodes-agent/"+ver+"/linux-amd64 -o ") || !strings.Contains(out, "header: Qits-Key: "+key+"\n") ||
				strings.Contains(out, "-H @- "+key) {
				t.Errorf("%s with a download key at %s: %v %s", name, public, err, out)
			}
		}
	}
	if out, err := run("a key without its secret", script, program, "QITS_NODES_TOKEN=qits_node_"+key); err != nil || strings.Contains(out, "header") {
		t.Errorf("%v %s", err, out)
	}
	for _, env := range [][]string{{with}, {with, "QITS_NODES_URL=http://nodes.example.net"}, {with, "QITS_NODES_URL=https://nodes.example.net", "QITS_NODES_FILES=http://x"}} {
		if out, err := run("plain", plain, program, env...); err == nil || strings.Contains(out, "curl") || !strings.Contains(out, "not complete") {
			t.Errorf("%v: %v %s", env[1:], err, out)
		}
	}

	e.Store.Release("")
	for _, path := range []string{"/join/sh", "/join/nodes-agent/linux-amd64"} {
		if res, body := fetch(t, e.URL+path); res.StatusCode != 503 || !strings.Contains(body, "unavailable") {
			t.Errorf("%s without a release: %d %s", path, res.StatusCode, body)
		}
	}
}

// A client that does not read its download is let go.
func TestADownloadEnds(t *testing.T) {
	server.DownloadIn(t, time.Second)
	e := testkit.Start(t)
	e.Store.Extra = make([]byte, 64<<20) // more than the sockets take
	c, err := net.Dial("tcp", strings.TrimPrefix(e.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "GET /join/nodes-agent/linux-amd64 HTTP/1.1\r\nHost: x\r\n\r\n")
	// No fixed wait: a busy service starts late, and a client that reads by then gets everything.
	for end := time.Now().Add(time.Minute); !e.Closed(c); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the service still holds a client that does not read")
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
	n, err := io.Copy(io.Discard, c)
	if err != nil || n >= 64<<20 {
		t.Errorf("%d bytes came after all, %v", n, err)
	}
}

// The time of a download does not end what comes after it on the same connection.
func TestAConnectionOutlivesADownload(t *testing.T) {
	server.DownloadIn(t, 500*time.Millisecond)
	e := testkit.Start(t)
	c, err := net.Dial("tcp", strings.TrimPrefix(e.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	in := bufio.NewReader(c)
	for _, path := range []string{"/join/nodes-agent/linux-amd64", "/join/sh"} {
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		res, err := http.ReadResponse(in, nil)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%s: %v", path, err)
		}
		if _, err := io.Copy(io.Discard, res.Body); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
	}
}

// The script's own curl, against a service that is busy at first.
func TestTheScriptTriesAgain(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	limits := server.NewLimits()
	limits.Downloads = rate.NewLimiter(rate.Every(2*time.Second), 1)
	limits.Downloads.Allow()
	e := testkit.StartLimited(t, limits)
	_, script := fetch(t, e.URL+"/join/sh")
	start := strings.Index(script, "fetch() {")
	end := strings.Index(script, "main() {")
	if start < 0 || end < start {
		t.Fatal("the script has another form")
	}
	to := filepath.Join(t.TempDir(), "agent")
	cmd := exec.Command("sh", "-c", strings.Replace(script[start:end], "--proto '=https' ", "", 1)+"fetch "+e.URL+"/join/nodes-agent/linux-amd64 -o "+to)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if raw, _ := os.ReadFile(to); !strings.HasPrefix(string(raw), "nodes-agent ") {
		t.Errorf("%q", raw)
	}
}

// An invitation made on release v1 keeps working after a nodes-control release v2 changes both join.sh and the agent
// binary: v1's line still fetches v1's script by SHA-256 and streams v1's agent binary from qits-artifacts, while
// unreferenced versions and malformed paths answer 404 on both private and public handlers.
func TestAnInvitationSurvivesARelease(t *testing.T) {
	const v1, v2, unreferenced = "2026.1224.93000", "2026.1230.100000", "2026.0101.000000"
	e := testkit.Start(t)
	e.Sync(t, "laptop")

	// Fake qits-artifacts with both v1 and v2 (and unreferenced, which must never be fetched).
	store := published{{v1, v1}}
	var probed []string
	var storeDown bool
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/daemons/") {
			probed = append(probed, r.URL.Path)
		}
		if storeDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		store.ServeHTTP(w, r)
	}))
	t.Cleanup(artSrv.Close)

	deploy := func(own string) (privateURL, publicURL string) {
		p := &programs.Programs{Own: testkit.Build(own), Base: artSrv.URL, HTTP: artSrv.Client(), Log: slog.New(slog.NewJSONHandler(e.Log, nil))}
		if err := p.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		e.Programs = p
		return e.Serve(t, e.Nodes, nil), e.Public(t, nil)
	}

	// Invite on v1.
	e.URL, _ = deploy(v1)
	var inv struct{ Token, Line string }
	e.Must(t, testkit.Admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop"}`, &inv)
	_, v1Script := fetch(t, e.URL+"/join/sh")
	v1SumArr := sha256.Sum256([]byte(v1Script))
	v1Sum := hex.EncodeToString(v1SumArr[:])
	if !strings.Contains(inv.Line, "/join/sh/"+v1Sum) {
		t.Fatalf("v1 line does not reference %s: %s", v1Sum, inv.Line)
	}
	v1Amd64 := store.program(v1, v1, "linux-amd64")

	// Release v2: both join.sh and nodes-agent change.
	rawJoinSh, err := os.ReadFile("join.sh")
	if err != nil {
		t.Fatal(err)
	}
	server.WithJoinScript(t, string(rawJoinSh)+"\n# v2 change\n")
	store = published{{v2, v2}, {v1, v1}, {unreferenced, unreferenced}}
	priv2, pub2 := deploy(v2)
	e.URL = priv2
	probed = nil

	// /join/sh now serves v2, while /join/sh/<v1Sum> still serves v1 on both private and public handlers.
	_, v2Script := fetch(t, priv2+"/join/sh")
	if v2Script == v1Script || !strings.Contains(v2Script, v2) {
		t.Fatalf("expected v2 script on /join/sh")
	}
	for name, base := range map[string]string{"private": priv2, "public": pub2} {
		res, got := fetch(t, base+"/join/sh/"+v1Sum)
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/x-shellscript; charset=utf-8" || res.Header.Get("Cache-Control") != "no-store" || got != v1Script {
			t.Errorf("%s /join/sh/<v1>: %d ct=%s cc=%s match=%v", name, res.StatusCode, res.Header.Get("Content-Type"), res.Header.Get("Cache-Control"), got == v1Script)
		}
		// Pinned v1 agent binary is streamed from qits-artifacts.
		res, bin := fetch(t, base+"/join/nodes-agent/"+v1+"/linux-amd64")
		if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" || bin != v1Amd64 {
			t.Errorf("%s /join/nodes-agent/v1: %d match=%v", name, res.StatusCode, bin == v1Amd64)
		}
		// Current v2 agent binary is served from memory (no store probe).
		beforeProbe := len(probed)
		res, bin2 := fetch(t, base+"/join/nodes-agent/"+v2+"/linux-amd64")
		if res.StatusCode != 200 || bin2 != store.program(v2, v2, "linux-amd64") || len(probed) != beforeProbe {
			t.Errorf("%s /join/nodes-agent/v2: %d probes=%d", name, res.StatusCode, len(probed)-beforeProbe)
		}
		// Unreferenced version returns 404 without probing qits-artifacts.
		beforeProbe = len(probed)
		if res, _ := fetch(t, base+"/join/nodes-agent/"+unreferenced+"/linux-amd64"); res.StatusCode != 404 || len(probed) != beforeProbe {
			t.Errorf("%s unreferenced version: %d probes=%d", name, res.StatusCode, len(probed)-beforeProbe)
		}
		// Malformed script hashes and paths return 404.
		for _, bad := range []string{
			"/join/sh/not-a-hash",
			"/join/sh/" + strings.ToUpper(v1Sum),
			"/join/sh/" + strings.Repeat("0", 64),
			"/join/sh/" + v1Sum + "/extra",
			"/join/nodes-agent/bad;ver/linux-amd64",
			"/join/nodes-agent/" + v1 + "/linux-386",
		} {
			if res, _ := fetch(t, base+bad); res.StatusCode != 404 {
				t.Errorf("%s %s: %d, want 404", name, bad, res.StatusCode)
			}
		}
	}

	// Pruned v1 from qits-artifacts returns 404; unreachable qits-artifacts returns 503 with Retry-After: 60.
	storeDown = true
	if res, _ := fetch(t, priv2+"/join/nodes-agent/"+v1+"/linux-amd64"); res.StatusCode != 503 || res.Header.Get("Retry-After") != "60" {
		t.Errorf("store down: %d Retry-After=%s", res.StatusCode, res.Header.Get("Retry-After"))
	}
	storeDown = false
	store = published{{v2, v2}}
	if res, _ := fetch(t, priv2+"/join/nodes-agent/"+v1+"/linux-amd64"); res.StatusCode != 404 {
		t.Errorf("pruned version: %d, want 404", res.StatusCode)
	}

	// v1's token still joins on v2.
	e.Must(t, "", "POST", "/join", testkit.JoinBody(inv.Token, "laptop"), nil)

	// Verify testkit.Store.OpenErr returns 503 on versioned endpoint too.
	e.Programs = nil
	e.Store.Release(v2)
	e.Store.OpenErr = errors.New("unreachable")
	privStore := e.Serve(t, e.Nodes, nil)
	if res, _ := fetch(t, privStore+"/join/nodes-agent/"+v1+"/linux-amd64"); res.StatusCode != 503 {
		t.Errorf("testkit.Store.OpenErr: %d, want 503", res.StatusCode)
	}
}
