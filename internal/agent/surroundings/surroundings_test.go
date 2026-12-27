package surroundings

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func has(answers map[string]string) Machine {
	return Machine{Exists: func(name string) bool {
		for line := range answers {
			if strings.Fields(line)[0] == name {
				return true
			}
		}
		return false
	}, Run: func(name string, args ...string) (string, error) {
		text, ok := answers[strings.Join(append([]string{name}, args...), " ")]
		if !ok {
			return "", errors.New("failed")
		}
		return text, nil
	}}
}

func TestOnlyWhatMattersIsAChange(t *testing.T) {
	before := has(map[string]string{
		"ip route show table all": "default via 192.168.1.1 dev eth0\n192.168.1.0/24 dev eth0\n172.17.0.0/16 dev docker0 linkdown\n",
		"nft -s list ruleset":     "chain INPUT {\naccept\naccept\n}\n",
		"iptables-save":           "# Generated on Monday\n:INPUT ACCEPT [10:200]\n-A INPUT -j ACCEPT\n",
	})
	after := has(map[string]string{
		"ip route show table all": "192.168.1.0/24 dev eth0\ndefault via 192.168.1.1 dev eth0\n172.17.0.0/16 dev docker0\nfe80::/64 dev veth12\n100.97.0.0/24 dev nodes0 src 100.97.0.2\nlocal 100.97.0.2 table local\n",
		"nft -s list ruleset":     "chain INPUT {\naccept\n}\n",
		"iptables-save":           "# Generated on Tuesday\n:INPUT ACCEPT [99:900]\n-A INPUT -j ACCEPT\n",
	})
	changes, docker := Changes(before.Look(), after.Look())
	if !slices.Equal(changes, []string{"firewall: - accept"}) || docker != 2 {
		t.Errorf("%q, docker %d", changes, docker)
	}
	if changes, docker := Changes(before.Look(), before.Look()); len(changes)+docker > 0 {
		t.Errorf("%q", changes)
	}
	// A command that fails now and did not before is a change; one that this machine has not got is none.
	gone := has(map[string]string{"nft x": "", "ip x": "", "iptables-save": "-A INPUT -j ACCEPT\n"})
	if changes, _ := Changes(before.Look(), gone.Look()); !slices.ContainsFunc(changes, func(c string) bool { return strings.Contains(c, "could not be read") }) || slices.ContainsFunc(changes, func(c string) bool { return strings.Contains(c, "resolvectl") }) {
		t.Errorf("%q", changes)
	}
	if got := before.Look().Unseen(); !slices.Equal(got, []string{"addresses", "DNS", "old tunnel"}) {
		t.Errorf("%q", got)
	}
	policy := has(map[string]string{"iptables-save": ":INPUT DROP [0:0]\n"})
	if changes, _ := Changes(has(map[string]string{"iptables-save": ":INPUT ACCEPT [5:6]\n"}).Look(), policy.Look()); len(changes) != 2 {
		t.Errorf("%q", changes)
	}
	if text := string(before.Look().Text()); !strings.Contains(text, "== routes\n") || !strings.Contains(text, "-A INPUT") {
		t.Error(text)
	}
}

func TestWhatCanStandInTheWay(t *testing.T) {
	for state, want := range map[string]string{"nodes0:unmanaged": "", "nodes0:connected (externally)": "", "eth0:connected": "", "nodes0:connected": "connected", "nodes0:disconnected": "disconnected"} {
		if got := has(map[string]string{"nmcli -g DEVICE,STATE device": "lo:unmanaged\n" + state + "\n"}).NetworkManager(); got != want {
			t.Errorf("%s: %q", state, got)
		}
	}
	for text, want := range map[string]bool{
		"Status: inactive\n": false, "Status: active\n": true, "Status: active\n\n27812/udp                  ALLOW       Anywhere\n": false,
		"Status: active\n\n22/tcp                     ALLOW       Anywhere\n127812/udp ALLOW Anywhere\n": true,
	} {
		if got := has(map[string]string{"ufw status": text}).Blocks(27812); got != want {
			t.Errorf("%q: %t", text, got)
		}
	}
	for text, want := range map[string]bool{
		"Status: inactive\n": false, "Status: active\n": true,
		"Status: active\n\n27813/tcp on nodes0         ALLOW       Anywhere\n":                          false,
		"Status: active\n\n27813/tcp                  ALLOW       100.97.0.0/24              # nodes\n": false,
		"Status: active\n\nAnywhere on nodes0         ALLOW       Anywhere\n":                           false,
		"Status: active\n\n27813/tcp on eth0          ALLOW       Anywhere\n":                           true,
		"Status: active\n\n27813/tcp                  ALLOW       192.168.1.0/24\n":                     true,
		"Status: active\n\n27813/tcp on nodes0         DENY        Anywhere\n":                          true,
		"Status: active\n\nAnywhere                   ALLOW       192.168.1.0/24\n":                     true,
		"Status: active\n\n27813/udp                  ALLOW       Anywhere\n":                           true,
	} {
		if got := has(map[string]string{"ufw status": text}).BlocksForward(); got != want {
			t.Errorf("%q: %t", text, got)
		}
	}
	if has(nil).BlocksForward() || has(nil).NetworkManager() != "" || has(nil).Blocks(27812) || has(nil).Old() != "" || has(nil).Has("100.97.0.1") {
		t.Error("a machine without all this")
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Time is virtual, so that a stalled machine does not count as a miss.
func TestTheWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		fake := transport(func(*http.Request) (*http.Response, error) {
			status := http.StatusOK
			if down.Load() {
				status = http.StatusServiceUnavailable
			}
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})
		end := Watch(&http.Client{Transport: fake}, "http://nodes.example.org")
		time.Sleep(500 * time.Millisecond)
		down.Store(true)
		since := time.Now()
		time.Sleep(time.Second)
		if missed := end(); len(missed) != 1 || missed[0].Sub(since) != 500*time.Millisecond {
			t.Errorf("%v", missed)
		}
	})
}
