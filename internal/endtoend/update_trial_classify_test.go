package endtoend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func healthyLookJSON(t *testing.T, p *program) string {
	t.Helper()
	var l look
	l.Installed = p.Build
	l.Keeper = p.Build
	l.Active = map[string]string{"nodes-agent": "active"}
	now := time.Now().Add(time.Second)
	l.Network.Version = p.Version
	l.Network.Service = "ok"
	l.Network.LastContact = now
	l.Network.Paths = []struct{ Way string }{{Way: "direct"}}
	l.Docker.Version = p.Version
	l.Docker.Service = "ok"
	l.Docker.LastContact = now
	raw, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSettlesClassification(t *testing.T) {
	base := &program{Name: "base", Version: "1.0.0", Build: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}

	t.Run("no answer times out as BROKEN", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		var got string
		r := &trial{
			t:     t,
			dir:   t.TempDir(),
			guest: srv.URL,
			poll:  10 * time.Millisecond,
			fail:  func(format string, args ...any) { got = fmt.Sprintf(format, args...) },
		}
		r.settles(base, 40*time.Millisecond)
		if !strings.HasPrefix(got, "BROKEN: base does not work within ") {
			t.Fatalf("expected BROKEN timeout, got %q", got)
		}
		if calls.Load() < 2 {
			t.Fatalf("expected settles to retry before timing out, got %d calls", calls.Load())
		}
	})

	t.Run("transient no answer recovers on retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) <= 2 {
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			_, _ = w.Write([]byte(healthyLookJSON(t, base)))
		}))
		defer srv.Close()

		var got string
		r := &trial{
			t:     t,
			dir:   t.TempDir(),
			guest: srv.URL,
			poll:  10 * time.Millisecond,
			fail:  func(format string, args ...any) { got = fmt.Sprintf(format, args...) },
		}
		r.settles(base, 500*time.Millisecond)
		if got != "" {
			t.Fatalf("expected settles to succeed after transient no-answer, got %q", got)
		}
		if calls.Load() < 3 {
			t.Fatalf("expected at least 3 calls, got %d", calls.Load())
		}
	})

	t.Run("guest command failure times out as RED", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("guest look crashed"))
		}))
		defer srv.Close()

		var got string
		r := &trial{
			t:     t,
			dir:   t.TempDir(),
			guest: srv.URL,
			poll:  10 * time.Millisecond,
			fail:  func(format string, args ...any) { got = fmt.Sprintf(format, args...) },
		}
		r.settles(base, 30*time.Millisecond)
		if got == "" {
			t.Fatal("expected failure")
		}
		if strings.HasPrefix(got, "BROKEN:") {
			t.Fatalf("expected RED (no BROKEN prefix), got %q", got)
		}
		if !strings.Contains(got, "it failed: guest look crashed") {
			t.Fatalf("expected guest failure reason, got %q", got)
		}
	})

	t.Run("invalid JSON from guest times out as RED", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not-json"))
		}))
		defer srv.Close()

		var got string
		r := &trial{
			t:     t,
			dir:   t.TempDir(),
			guest: srv.URL,
			poll:  10 * time.Millisecond,
			fail:  func(format string, args ...any) { got = fmt.Sprintf(format, args...) },
		}
		r.settles(base, 30*time.Millisecond)
		if got == "" {
			t.Fatal("expected failure")
		}
		if strings.HasPrefix(got, "BROKEN:") {
			t.Fatalf("expected RED (no BROKEN prefix), got %q", got)
		}
	})

	t.Run("agent fault times out as RED", func(t *testing.T) {
		other := &program{Name: "other", Version: "0.9.0", Build: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(healthyLookJSON(t, other)))
		}))
		defer srv.Close()

		var got string
		r := &trial{
			t:     t,
			dir:   t.TempDir(),
			guest: srv.URL,
			poll:  10 * time.Millisecond,
			fail:  func(format string, args ...any) { got = fmt.Sprintf(format, args...) },
		}
		r.settles(base, 30*time.Millisecond)
		if got == "" {
			t.Fatal("expected failure")
		}
		if strings.HasPrefix(got, "BROKEN:") {
			t.Fatalf("expected RED (no BROKEN prefix), got %q", got)
		}
		if !strings.Contains(got, "installed is bbbbbbbb and not base") {
			t.Fatalf("expected agent fault reason, got %q", got)
		}
	})
}

func TestUpdateTrialScriptClassify(t *testing.T) {
	script := filepath.Join("..", "..", "docs", "trials", "update-trial.sh")

	runClassify := func(t *testing.T, code, name, most, logBody, consoleBody string) (string, string) {
		t.Helper()
		dir := t.TempDir()
		logPath := filepath.Join(dir, "case.log")
		consolePath := filepath.Join(dir, "console.txt")
		if err := os.WriteFile(logPath, []byte(logBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(consolePath, []byte(consoleBody), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", `source "$1" && classify "$2" "$3" "$4" "$5" "$6"`, "_", script, code, name, most, logPath, consolePath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("classify failed: %v\n%s", err, out)
		}
		line := strings.TrimSuffix(string(out), "\n")
		if strings.Contains(line, "\n") {
			t.Fatalf("classify output contains raw newline: %q", string(out))
		}
		result, why, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("classify output missing tab separator: %q", string(out))
		}
		if strings.ContainsAny(why, "\r\n\t") {
			t.Fatalf("why contains raw CR/LF/tab: %q", why)
		}
		return result, why
	}

	failLog := "    update_trial_test.go:545: base does not work within 3m0s: installed is bbbbbbbb\n    --- FAIL: TestTheUpdateTrial/bad-ends (12.00s)\n"
	passLog := "    update_cases_test.go:100: 12:00:00     PROOF: good rolled back\n    --- PASS: TestTheUpdateTrial/bad-ends (12.00s)\n"
	passNoProofLog := "    --- PASS: TestTheUpdateTrial/bad-ends (12.00s)\n"
	brokenLog := "    update_trial_test.go:543: BROKEN: base does not work within 3m0s: context deadline exceeded\n    --- FAIL: TestTheUpdateTrial/bad-ends (12.00s)\n"

	t.Run("Oops overrides RED", func(t *testing.T) {
		res, why := runClassify(t, "1", "bad-ends", "60", failLog, "booting...\r\n[   42.100] Oops: general protection fault\tcpu=0\r\n")
		if res != "BROKEN" {
			t.Fatalf("result = %q, want BROKEN", res)
		}
		if !strings.Contains(why, "Oops: general protection fault") {
			t.Fatalf("why = %q, want Oops line", why)
		}
	})

	t.Run("kernel BUG overrides RED", func(t *testing.T) {
		res, why := runClassify(t, "1", "bad-ends", "60", failLog, "booting...\n[   88.200] kernel BUG at mm/slub.c:412!\n")
		if res != "BROKEN" {
			t.Fatalf("result = %q, want BROKEN", res)
		}
		if !strings.Contains(why, "kernel BUG at mm/slub.c:412!") {
			t.Fatalf("why = %q, want kernel BUG line", why)
		}
	})

	t.Run("Oops overrides timeout and BROKEN log", func(t *testing.T) {
		res, why := runClassify(t, "124", "bad-ends", "60", brokenLog, "[   99.000] Oops: 0000 [#1] SMP\n")
		if res != "BROKEN" {
			t.Fatalf("result = %q, want BROKEN", res)
		}
		if !strings.Contains(why, "Oops: 0000 [#1] SMP") {
			t.Fatalf("why = %q, want Oops line", why)
		}
	})

	t.Run("Oops overrides PASS without PROOF", func(t *testing.T) {
		res, why := runClassify(t, "0", "bad-ends", "60", passNoProofLog, "[   10.000] Oops: early crash\n")
		if res != "BROKEN" {
			t.Fatalf("result = %q, want BROKEN", res)
		}
		if !strings.Contains(why, "Oops: early crash") {
			t.Fatalf("why = %q, want Oops line", why)
		}
	})

	t.Run("normal RED without kernel crash", func(t *testing.T) {
		res, why := runClassify(t, "1", "bad-ends", "60", failLog, "booting...\nsystemd started\n")
		if res != "RED" {
			t.Fatalf("result = %q, want RED", res)
		}
		if !strings.Contains(why, "base does not work within 3m0s") {
			t.Fatalf("why = %q, want test failure", why)
		}
	})

	t.Run("PASSED with PROOF stays PASSED despite earlier Oops in console", func(t *testing.T) {
		res, why := runClassify(t, "0", "bad-ends", "60", passLog, "[    1.000] Oops: retried boot\n[    5.000] systemd started\n")
		if res != "PASSED" {
			t.Fatalf("result = %q, want PASSED", res)
		}
		if why != "" {
			t.Fatalf("why = %q, want empty", why)
		}
	})

	t.Run("long console crash line with NUL and tabs is bounded and sanitized", func(t *testing.T) {
		longLine := "\x00boot\n[  12.3] Oops:\t" + strings.Repeat("x", 400) + "\r\n"
		res, why := runClassify(t, "1", "bad-ends", "60", failLog, longLine)
		if res != "BROKEN" {
			t.Fatalf("result = %q, want BROKEN", res)
		}
		if !strings.Contains(why, "Oops:") {
			t.Fatalf("why = %q, want Oops line", why)
		}
		if len(why) > 300 {
			t.Fatalf("len(why) = %d, want <= 300", len(why))
		}
	})
}
