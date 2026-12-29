// Command guest is what docs/trials/update-trial.sh has inside its virtual machine. It runs as root there, and nowhere else.
//
//	guest serve                      runs what is posted to it with bash, for the trial outside
//	guest look                       says how the agent of this machine is, as JSON
//	guest watch <file>               writes a line whenever the status of a process of the agent changes
//	guest cut <n> <directory> <name> cuts the power when a file gets that name for the n-th time; with a>b when b comes after that
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const units = "/etc/systemd/system/"

func main() {
	switch os.Args[1] {
	case "serve":
		http.HandleFunc("POST /run", run)
		panic(http.ListenAndServe(":9999", nil))
	case "look":
		_ = json.NewEncoder(os.Stdout).Encode(look())
	case "watch":
		watch(os.Args[2])
	case "cut":
		n, _ := strconv.Atoi(os.Args[2])
		cut(n, os.Args[3], os.Args[4])
	}
}

func run(w http.ResponseWriter, r *http.Request) {
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = r.Body
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.WriteHeader(http.StatusTeapot)
	}
	_, _ = w.Write(out)
	if err != nil {
		fmt.Fprintf(w, "\n%v", err)
	}
}

// Look is how the agent is. The trial outside reads it.
type Look struct {
	Boot, Installed, Keeper string            // the boot, and the builds of the two programs
	Units                   string            // which of the units are not those of the installed program
	Active                  map[string]string // of the three units
	Restarts                map[string]string
	Left                    []string // files that an update leaves in the middle
	Life                    struct {
		Keeper, Unit string
		Starts       int
	}
	Journal struct {
		Step       string
		Cuts       int
		Tries      int
		Reason     string
		Failed     *struct{ Reason string }
		Unreadable bool
	}
	Network, Docker Status
}

// Status is that of one process.
type Status struct {
	Version, Service       string
	LastContact, WrittenAt time.Time
	Paths                  []struct{ Way string }
}

var mark = regexp.MustCompile(`nodes-agent-build:([0-9a-f]{64})`)

func build(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "none"
	}
	if m := mark.FindSubmatch(raw); m != nil {
		return string(m[1])
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func says(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, name, args...).Output()
	return strings.TrimSpace(string(out))
}

func look() (l Look) {
	raw, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	l.Boot = strings.TrimSpace(string(raw))
	const program = "/usr/local/bin/nodes-agent"
	l.Installed, l.Keeper = build(program), build("/var/lib/nodes-agent-update/nodes-agent")
	l.Active, l.Restarts = map[string]string{}, map[string]string{}
	for unit, args := range map[string][]string{"nodes-agent": {"unit"}, "nodes-agent-docker": {"unit", "docker"}, "nodes-agent-update": {"unit", "update"}} {
		l.Active[unit] = says("systemctl", "is-active", unit)
		l.Restarts[unit] = says("systemctl", "show", "-p", "NRestarts", "--value", unit)
		if now, err := os.ReadFile(units + unit + ".service"); err != nil || strings.TrimSpace(string(now)) != says(program, args...) {
			l.Units += unit + " "
		}
	}
	for _, p := range []string{"/usr/local/bin/*", units + "*.back", units + "*.tmp", units + "nodes-agent-update-trial*", "/var/lib/nodes-agent-update/*"} {
		files, _ := filepath.Glob(p)
		for _, f := range files {
			if b := filepath.Base(f); f != program && !strings.HasSuffix(b, ".old") && !strings.HasSuffix(b, ".absent") && // what the runner of qits-system keeps
				b != "nodes-agent" && b != "state.json" && b != "life.json" && b != "lock" {
				l.Left = append(l.Left, f)
			}
		}
	}
	if raw, err := os.ReadFile("/var/lib/nodes-agent-update/state.json"); err == nil && json.Unmarshal(raw, &l.Journal) != nil {
		l.Journal.Unreadable = true
	}
	if raw, err := os.ReadFile("/var/lib/nodes-agent-update/life.json"); err == nil {
		_ = json.Unmarshal(raw, &l.Life)
	}
	l.Network, l.Docker = status("nodes-agent"), status("nodes-agent-docker")
	return l
}

func status(of string) (s Status) {
	raw, _ := os.ReadFile("/run/" + of + "/status.json")
	_ = json.Unmarshal(raw, &s)
	return s
}

func watch(file string) {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	said := map[string]string{}
	for ; ; time.Sleep(500 * time.Millisecond) {
		for _, p := range []string{"nodes-agent", "nodes-agent-docker"} {
			s := status(p)
			reached := 0
			for _, w := range s.Paths {
				if w.Way != "" && w.Way != "none" {
					reached++
				}
			}
			line := fmt.Sprintf("%s version=%s service=%q lastContact=%s reaches=%d", p, s.Version, s.Service, s.LastContact.UTC().Format(time.TimeOnly), reached)
			if said[p] != line {
				said[p] = line
				fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format("15:04:05.0"), line)
			}
		}
	}
}

// cut ends the machine like a power cut: the kernel resets it at once, nothing is written out before, and QEMU ends instead of a new start (-no-reboot).
func cut(n int, dir, name string) {
	power, err := os.OpenFile("/proc/sysrq-trigger", os.O_WRONLY, 0)
	if err != nil {
		panic(err)
	}
	fd, err := syscall.InotifyInit()
	if err == nil {
		_, err = syscall.InotifyAddWatch(fd, dir, syscall.IN_MOVED_TO|syscall.IN_CREATE)
	}
	if err != nil {
		panic(err)
	}
	fmt.Println("ready")
	name, then, _ := strings.Cut(name, ">")
	for buf := make([]byte, 64<<10); ; {
		size, err := syscall.Read(fd, buf)
		if err != nil {
			continue
		}
		for at := 0; at < size; {
			e := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[at]))
			at += syscall.SizeofInotifyEvent
			if string(bytes.TrimRight(buf[at:at+int(e.Len)], "\x00")) == name {
				if n--; n == 0 && then == "" {
					_, _ = power.WriteString("b")
				} else if n == 0 {
					n, name, then = 1, then, ""
				}
			}
			at += int(e.Len)
		}
	}
}
