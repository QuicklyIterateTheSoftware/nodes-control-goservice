package server_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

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
	if !strings.Contains(script, "join --url '"+host+"' --audience 'nodes-control."+testkit.Domain+"'") {
		t.Error("the script names another service")
	}
	_, program := fetch(t, e.URL+"/join/nodes-agent/linux-amd64")

	run := func(name, script string, fetched string) (string, error) {
		dir := t.TempDir()
		started := "#!/bin/sh\necho \"started: $*\"\n"
		_ = os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\nwhile [ $# -gt 1 ]; do shift; done\nprintf '%s' '"+fetched+"' > \"$1\"\n"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "id"), []byte("#!/bin/sh\necho 0\n"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "uname"), []byte("#!/bin/sh\n[ \"$1\" = -m ] && echo x86_64 || echo Linux\n"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "started"), []byte(started), 0o755)
		bin := filepath.Join(dir, "bin")
		script = strings.NewReplacer("/usr/local/bin", bin, "/dev/tty", "/dev/null", `"$file" join`, filepath.Join(dir, "started")+" join").Replace(script)
		cmd := exec.Command("sh")
		cmd.Stdin, cmd.Env = strings.NewReader(script), []string{"PATH=" + dir + ":" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if left, _ := os.ReadDir(bin); len(left) != 0 {
			t.Errorf("%s: %d files are left", name, len(left))
		}
		return string(out), err
	}
	program = strings.TrimSuffix(program, "\n")
	if out, err := run("another file", script, program); err == nil || strings.Contains(out, "started") || !strings.Contains(out, "Nothing was changed") {
		t.Errorf("a file with another checksum: %v %s", err, out)
	}
	if out, err := run("the file", script, program+"\n"); err != nil || !strings.Contains(out, "started: join --url "+host) {
		t.Errorf("%v %s", err, out)
	}
	for cut := 1; cut < len(script)-2; cut += 97 { // a download that ends early
		if out, _ := run("cut", script[:cut], program+"\n"); strings.Contains(out, "started") || strings.Contains(out, "Downloading") {
			t.Fatalf("cut after %d bytes it runs: %s", cut, out)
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
	time.Sleep(2 * time.Second)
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
	start := strings.Index(script, "  curl --proto '=https' -fsSL --")
	end := strings.Index(script, " ||\n    die 'the download failed")
	if start < 0 || end < start {
		t.Fatal("the script has another form")
	}
	to := filepath.Join(t.TempDir(), "agent")
	line := strings.ReplaceAll(strings.Replace(script[start:end], " --proto '=https'", "", 1), // the service here has no certificate
		"https://nodes."+testkit.Domain, e.URL)
	cmd := exec.Command("sh", "-c", "platform=linux-amd64 file="+to+"\n"+line)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if raw, _ := os.ReadFile(to); !strings.HasPrefix(string(raw), "nodes-agent ") {
		t.Errorf("%q", raw)
	}
}
