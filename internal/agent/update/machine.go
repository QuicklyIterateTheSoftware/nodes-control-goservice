package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// Disk is every change of a file. Each one is whole or not there after a power cut, and lasts before the next one begins.
type Disk interface {
	Replace(path string, mode fs.FileMode, content func(io.Writer) error) error
	Rename(from, to string) error
	Remove(path string) error // one that is not there is no error
}

type disk struct{}

func (disk) Replace(path string, mode fs.FileMode, content func(io.Writer) error) error {
	return statefile.Replace(path, mode, content)
}

// Rename needs no space. Both are in one directory.
func (disk) Rename(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	sync(filepath.Dir(to))
	return nil
}

func (disk) Remove(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	sync(filepath.Dir(path))
	return err
}

func sync(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// Door is the control service, as this node.
type Door interface {
	Update(ctx context.Context, q control.UpdateQuestion) (control.UpdateAnswer, error)
	Program(ctx context.Context, platform string, to io.Writer) error
}

// door makes the calls of the node that this machine is now. The state is read each time: a join can have made it another node.
func door(s service.Service, h *http.Client) func() (Door, func(), error) {
	var is *agent.Identity
	var c *control.Client
	return func() (Door, func(), error) {
		id, err := agent.LoadIdentity(s.StateDir(), s.ControlFile())
		if err != nil {
			return nil, nil, err
		}
		if !is.Same(id) {
			is, c = id, id.Client(agent.Calling{HTTP: h, Addresses: id.Addresses, Through: func() []netip.Addr { return agent.Reached(s.StateDir(), s.RuntimeDir(), time.Now()) }})
		}
		return c, c.HTTP.CloseIdleConnections, nil // nothing is held open between two questions
	}
}

// limited keeps the beginning of what a command says.
type limited struct{ kept bytes.Buffer }

func (l *limited) Write(b []byte) (int, error) {
	l.kept.Write(b[:min(len(b), 64<<10-l.kept.Len())])
	return len(b), nil
}

func (l *limited) String() string { return l.kept.String() }

// program runs one, for its output and its exit code. The error is of one that did not run to its end.
func program(ctx context.Context, path string, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var out limited
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout, cmd.WaitDelay = &out, time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 && ctx.Err() == nil {
		return out.String(), exit.ExitCode(), nil
	}
	return out.String(), 0, err
}

func systemctl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var out, errs limited
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	// In a unit that sees the system read-only, some versions could take that for a chroot, where they do nothing and say that all is well.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "SYSTEMD_IGNORE_CHROOT=1")
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &out, &errs, time.Second
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errs.String()))
	}
	return out.String(), nil
}

// process is what systemd says of a unit.
type process struct {
	active   string
	pid      int
	restarts int  // since somebody started it, -1 when this systemd does not say
	job      bool // systemd has something to do with it that waits, or goes on
}

// stopped is of one that a person has stopped, or that is not there: one that crashes is "activating" or "failed".
func (p process) stopped() bool { return p.active == "inactive" && !p.job }

// waits is of one that systemd starts in a moment, as at a start of the machine.
func (p process) waits() bool { return p.active == "inactive" && p.job }

// off is of one that nobody else may start: a person has stopped it, or systemd starts it itself, with the files that are there then.
func (p process) off() bool { return p.active == "inactive" || p.active == "deactivating" }

func (u *updater) look(ctx context.Context, unit string) (process, error) {
	out, err := u.Systemctl(ctx, "show", "-p", "ActiveState", "-p", "MainPID", "-p", "NRestarts", "-p", "Job", unit)
	if err != nil {
		return process{}, err
	}
	p := process{restarts: -1}
	for line := range strings.Lines(out) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch n, err := strconv.Atoi(value); {
		case name == "ActiveState":
			p.active = value
		case err != nil:
		case name == "MainPID":
			p.pid = n
		case name == "NRestarts":
			p.restarts = n
		case name == "Job":
			p.job = n != 0
		}
	}
	if p.active == "" {
		return p, fmt.Errorf("systemd does not say how %s is", unit)
	}
	return p, nil
}

// status is what this reads of the status files of the other two. An old keeper reads those of a new program, so what is here stays as it is.
type status struct {
	Version     string    `json:"version"`
	Service     string    `json:"service"`
	LastContact time.Time `json:"lastContact"`
	WrittenAt   time.Time `json:"writtenAt"`
	Paths       []struct {
		Way string `json:"way"`
	} `json:"paths"`
}

func read(dir string) (st status) {
	if raw, err := statefile.Read(filepath.Join(dir, "status.json"), 4<<20); err == nil && json.Unmarshal(raw, &st) != nil {
		return status{}
	}
	return st
}

func (s status) reaches() bool {
	for _, p := range s.Paths {
		if p.Way != "" && p.Way != control.WayNone {
			return true
		}
	}
	return false
}

// file is a program: its SHA-256, and the build that it names, or its SHA-256 when it names none.
type file struct{ sum, build string }

var buildMark = regexp.MustCompile(`nodes-agent-build:([0-9a-f]{64})`)

// identify reads a program piece by piece: it has some 20 MB.
func identify(path string) (file, error) {
	f, err := os.Open(path)
	if err != nil {
		return file{}, err
	}
	defer f.Close()
	h := sha256.New()
	const overlap = 128 // more than a mark has
	buf, kept, build := make([]byte, 64<<10), 0, ""
	for {
		n, err := f.Read(buf[kept:])
		h.Write(buf[kept : kept+n])
		all := buf[:kept+n]
		if build == "" {
			if m := buildMark.FindSubmatch(all); m != nil {
				build = string(m[1])
			}
		}
		kept = copy(buf, all[max(0, len(all)-overlap):])
		if err == io.EOF {
			break
		}
		if err != nil {
			return file{}, err
		}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if build == "" {
		build = sum
	}
	return file{sum: sum, build: build}, nil
}

func sumOf(content []byte) string {
	s := sha256.Sum256(content)
	return hex.EncodeToString(s[:])
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func regular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// copyOf is the content of another file, for Disk.Replace.
func copyOf(path string) func(io.Writer) error {
	return func(to io.Writer) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(to, f)
		return err
	}
}

func bytesOf(content []byte) func(io.Writer) error {
	return func(to io.Writer) error {
		_, err := to.Write(content)
		return err
	}
}
