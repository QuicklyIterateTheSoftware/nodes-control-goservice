// Package surroundings looks at the machine around the agent, which the agent has to leave as it is: its routes, DNS and
// firewall, and the tunnel of qits-node-tunnel. It only reads.
package surroundings

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/machine"
)

// The old tunnel of qits-network-access.
const (
	OldTunnel    = "qits-node-tunnel"
	OldInterface = "qits0"
)

// Machine is where to look. The zero value is this one.
type Machine struct {
	// Run is the output of a command, and Exists whether there is one of that name.
	Run    func(name string, args ...string) (string, error)
	Exists func(name string) bool
	// Host is the hostname.
	Host func() string
}

func (m Machine) run(name string, args ...string) (string, error) {
	if m.Run != nil {
		return m.Run(name, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return string(out), err
}

func (m Machine) exists(name string) bool {
	if m.Exists != nil {
		return m.Exists(name)
	}
	_, err := exec.LookPath(name)
	return err == nil
}

// Hostname is the machine's own name, without its domain.
func (m Machine) Hostname() string {
	host := ""
	if m.Host != nil {
		host = m.Host()
	} else {
		host, _ = os.Hostname()
	}
	host, _, _ = strings.Cut(host, ".")
	return host
}

// part is one thing that has to stay as it is.
type part struct {
	name     string
	commands [][]string
}

var parts = []part{
	{"addresses", [][]string{{"ip", "-br", "addr"}}},
	{"routes", [][]string{{"ip", "rule"}, {"ip", "-6", "rule"}, {"ip", "route", "show", "table", "all"}, {"ip", "-6", "route", "show", "table", "all"}}},
	{"DNS", [][]string{{"cat", "/etc/resolv.conf"}, {"resolvectl", "dns"}, {"resolvectl", "domain"}}},
	{"firewall", [][]string{{"nft", "-s", "list", "ruleset"}, {"iptables-save"}, {"ip6tables-save"}}},
	{"old tunnel", [][]string{{"systemctl", "show", OldTunnel, "-p", "ActiveState,MainPID,ActiveEnterTimestamp"}}},
}

var (
	// noise changes by itself: how long an address or a route still counts, and the packets of a firewall's rule.
	noise = regexp.MustCompile(` expires \d+sec| (valid|preferred)_lft \S+|\[\d+:\d+\]`)
	// others are lines of the agent itself, of the ends of cables of containers, and comments.
	others = regexp.MustCompile(`\b` + machine.Interface + `\b|\bveth|^\s*#`)
	// dockers are lines that docker writes whenever a container starts or ends.
	dockers = regexp.MustCompile(`(?i)docker|\bbr-[0-9a-f]{12}\b`)
)

// own is how each address of the nodes' network begins, a /24.
var own = strings.TrimSuffix(control.Network.Addr().String(), "0")

// Snapshot is the state of the machine's parts, each with its lines.
type Snapshot map[string][]string

// Look takes a snapshot. A command that this machine has not got is left out; one that fails is a line of its own.
func (m Machine) Look() Snapshot {
	out := Snapshot{}
	for _, p := range parts {
		lines, read := []string{}, false
		for _, c := range p.commands {
			if !m.exists(c[0]) {
				continue
			}
			text, err := m.run(c[0], c[1:]...)
			if err != nil {
				lines = append(lines, "("+strings.Join(c, " ")+" could not be read)")
				continue
			}
			read = true
			for line := range strings.Lines(text) {
				line = strings.TrimSpace(noise.ReplaceAllString(line, ""))
				if line != "" && !others.MatchString(line) && !strings.Contains(line, own) {
					lines = append(lines, line)
				}
			}
		}
		if read {
			out[p.name] = lines
		}
	}
	return out
}

// Unseen are the parts of which nothing could be read, so that nobody says they are as they were.
func (s Snapshot) Unseen() (names []string) {
	for _, p := range parts {
		if _, ok := s[p.name]; !ok {
			names = append(names, p.name)
		}
	}
	return names
}

// Text is the snapshot for a file.
func (s Snapshot) Text() []byte {
	var out bytes.Buffer
	for _, p := range parts {
		fmt.Fprintf(&out, "== %s\n", p.name)
		for _, line := range s[p.name] {
			fmt.Fprintln(&out, line)
		}
	}
	return out.Bytes()
}

// Changes are the lines that are gone (-) or new (+), each with its part. What docker wrote is only counted.
func Changes(before, after Snapshot) (changes []string, docker int) {
	for _, p := range parts {
		left := map[string]int{}
		for _, line := range before[p.name] {
			left[line]--
		}
		for _, line := range after[p.name] {
			left[line]++
		}
		for _, side := range []struct {
			sign  string
			lines []string
		}{{"-", before[p.name]}, {"+", after[p.name]}} {
			for _, line := range side.lines {
				if n := left[line]; n == 0 || (n < 0) != (side.sign == "-") {
					continue
				} else if n < 0 {
					left[line]++
				} else {
					left[line]--
				}
				if dockers.MatchString(line) {
					docker++
					continue
				}
				changes = append(changes, p.name+": "+side.sign+" "+line)
			}
		}
	}
	return changes, docker
}

// NetworkManager says what NetworkManager does with the agent's interface when it could take the address away, or "".
func (m Machine) NetworkManager() string {
	if !m.exists("nmcli") {
		return ""
	}
	text, _ := m.run("nmcli", "-g", "DEVICE,STATE", "device")
	for line := range strings.Lines(text) {
		if state, ok := strings.CutPrefix(strings.TrimSpace(line), machine.Interface+":"); ok && state != "unmanaged" && state != "connected (externally)" {
			return state
		}
	}
	return ""
}

// Blocks reports whether ufw runs and has no rule for the UDP port.
func (m Machine) Blocks(port int) bool {
	if !m.exists("ufw") || port == 0 {
		return false
	}
	text, _ := m.run("ufw", "status")
	return strings.Contains(text, "Status: active") && !regexp.MustCompile(fmt.Sprintf(`(?m)^%d(/udp)?\s+ALLOW`, port)).MatchString(text)
}

// BlocksForward reports whether ufw runs and has no rule for the TCP port at which the agent passes calls on.
func (m Machine) BlocksForward() bool {
	if !m.exists("ufw") {
		return false
	}
	text, _ := m.run("ufw", "status")
	return strings.Contains(text, "Status: active") && !forwardRule.MatchString(text)
}

var forwardRule = regexp.MustCompile(fmt.Sprintf(`(?m)^(%d(/tcp)?( on %s)?|Anywhere on %[2]s)\s+ALLOW( IN)?\s+(Anywhere|%s)\s*(#.*)?$`,
	control.ForwardPort, machine.Interface, regexp.QuoteMeta(control.Network.String())))

// Has reports whether the agent's interface has the address.
func (m Machine) Has(address string) bool {
	text, _ := m.run("ip", "-br", "addr", "show", machine.Interface)
	return slices.ContainsFunc(strings.Fields(text), func(a string) bool { a, _, _ = strings.Cut(a, "/"); return a == address })
}

// Unit has the asked properties of a systemd unit.
func (m Machine) Unit(name string, properties ...string) map[string]string {
	out := map[string]string{}
	text, _ := m.run("systemctl", "show", name, "-p", strings.Join(properties, ","))
	for line := range strings.Lines(text) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			out[key] = value
		}
	}
	return out
}

// Old is the state of the old tunnel's service, "" when this machine has none.
func (m Machine) Old() string {
	u := m.Unit(OldTunnel, "LoadState", "ActiveState")
	if u["LoadState"] != "loaded" {
		return ""
	}
	return u["ActiveState"]
}

// Ready asks the control service at url for its health. There is an answer when status is not 0; tunnel says whether
// it came through the old tunnel.
func Ready(ctx context.Context, client *http.Client, url string, limit time.Duration) (status int, tunnel bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) {
		if a, err := netip.ParseAddrPort(c.Conn.LocalAddr().String()); err == nil {
			tunnel = slices.Contains(addressesOf(OldInterface), a.Addr().Unmap())
		}
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/nodes/q/health/ready", nil)
	if err != nil {
		return 0, false, err
	}
	req.Close = true // each question makes its own way
	res, err := client.Do(req)
	if err != nil {
		return 0, tunnel, err
	}
	res.Body.Close()
	return res.StatusCode, tunnel, nil
}

func addressesOf(name string) (out []netip.Addr) {
	i, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, _ := i.Addrs()
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr().Unmap())
		}
	}
	return out
}

// Watch asks every second whether the way to the control service works. The function that it returns ends that, and
// gives the times at which there was no answer.
func Watch(client *http.Client, url string) (end func() []time.Time) {
	ctx, cancel := context.WithCancel(context.Background())
	var missed []time.Time
	var running sync.WaitGroup
	running.Go(func() {
		for {
			at := time.Now()
			if status, _, _ := Ready(ctx, client, url, 3*time.Second); status != http.StatusOK && ctx.Err() == nil {
				missed = append(missed, at)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	})
	return func() []time.Time {
		cancel()
		running.Wait()
		return missed
	}
}
