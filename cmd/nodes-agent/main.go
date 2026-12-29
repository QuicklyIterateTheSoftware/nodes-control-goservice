// Command nodes-agent makes a machine a node of the network of the qits project nodes, and keeps it one.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/machine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/update"
)

// version is set by the build of a release: -ldflags "-X main.version=2026.1224.93000".
var version = "dev"

// build says what the program was made of, whatever its version: "nodes-agent-build:" and the SHA-256 of the program that
// the same source gives without a version (docker/Dockerfile). The runner of qits-system and the control service find it
// in the file, and restart no agent for a release that does not change it.
var build = ""

// client is for tests; nil is the real thing.
var client *http.Client

const usage = `nodes-agent makes this machine a node of the network.

  nodes-agent join --url https://nodes.<domain>
        joins, or joins again, starts the services, and says whether the node works and whether anything else on the
        machine changed. The join token comes from the environment, QITS_NODES_TOKEN, or from the file of --token-file, or it
        is asked for. As an argument everybody could see it. ` + "`qits nodes invite`" + ` prints the whole line for a machine.
  nodes-agent status
        shows how this node reaches the others, and how it gets along with the machine. It ends with 1 when something is wrong.
        What it says about containers does not count for that.
  nodes-agent use off
        ends the use of the shared networks of other nodes at once, when traffic goes wrong. The packets go the way that they went before.
        It stays so until an admin begins a new trial.
  nodes-agent install
        puts this version of the program in the place of the one that runs.
  nodes-agent uninstall
        removes the services, their keys and the program. Containers stay as they are.
  nodes-agent run
        is what the service does. In a container it is the only command: it joins by itself with
        NODES_AGENT_URL and NODES_AGENT_TOKEN_FILE (or NODES_AGENT_TOKEN), keeps its state in
        /var/lib/nodes-agent, and needs /dev/net/tun and the capability NET_ADMIN.
  nodes-agent docker
        is what the second service does: it runs the containers that the control service gives to this node, with the Docker
        of the machine. The network does not need it.
  nodes-agent update
        is what the third service does: it installs the version of the agent that the control service offers, watches it, and puts the
        old one back when that does not work. To switch it off: sudo systemctl disable --now nodes-agent-update
        With --check it only asks the control service once, and with --install it installs that service where it is missing or does not work.
        With --try it shows that it could do all that, and changes nothing. An older version asks a new one for it.
  nodes-agent version
  nodes-agent unit
        prints the systemd unit of this version, for the runner of qits-system, which updates the agent.
  nodes-agent unit docker
        prints the unit of the second service.
  nodes-agent unit update
        prints the unit of the third service.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, service.Service{WSL2: machine.WSL2NAT()}))
}

func run(args []string, in io.Reader, out, errs io.Writer, s service.Service) int {
	if len(args) == 0 {
		fmt.Fprint(errs, usage)
		return 2
	}
	command, args := args[0], args[1:]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(errs)
	flags.Usage = func() { fmt.Fprint(errs, usage) }
	var url, audience, tokenFile string
	if command == "join" {
		flags.StringVar(&url, "url", "", "")
		flags.StringVar(&audience, "audience", "", "")
		flags.StringVar(&tokenFile, "token-file", "", "")
	}
	var installing, checking, trying, retrying bool
	if command == "update" {
		flags.BoolVar(&installing, "install", false, "")
		flags.BoolVar(&checking, "check", false, "")
		flags.BoolVar(&trying, "try", false, "")
		flags.BoolVar(&retrying, "retry", false, "")
	}
	err := flags.Parse(args)
	second := command == "unit" && flags.NArg() == 1 && flags.Arg(0) == "docker"
	third := command == "unit" && flags.NArg() == 1 && flags.Arg(0) == "update"
	useOff := command == "use" && flags.NArg() == 1 && flags.Arg(0) == "off"
	if err != nil || flags.NArg() > 0 && !second && !third && !useOff || installing && checking || trying && (installing || checking) || retrying && !installing || command == "use" && !useOff {
		if err == nil {
			fmt.Fprint(errs, usage)
		}
		return 2
	}
	if s.Warn == nil {
		s.Warn = func(err error) { fmt.Fprintln(errs, "nodes-agent:", err) }
	}
	if command == "join" { // it catches the signals later
		if err := join(url, audience, tokenFile, in, out, s); err != nil {
			fmt.Fprintln(errs, "nodes-agent:", err)
			return 1
		}
		return 0
	}
	ctx, stop := caught()
	defer stop()
	switch command {
	case "update":
		switch {
		case installing && retrying:
			err = installUpdaterRetry(ctx, errs, s)
		case installing:
			err = installUpdater(ctx, s, starting)
		case checking:
			err = update.Check(ctx, updateOptions(errs, s))
		case trying:
			err = update.Try(ctx, updateOptions(errs, s))
		default:
			err = update.Run(ctx, updateOptions(errs, s))
		}
	case "docker":
		err = startDocker(ctx, slog.New(slog.NewTextHandler(errs, nil)), s)
	case "run":
		err = start(ctx, slog.New(slog.NewTextHandler(errs, nil)))
	case "status":
		return status(out, errs, s)
	case "limit":
		err = limit(s)
	case "use":
		var started bool
		started, err = s.UseOff(func(dir string) error {
			n, err := agent.UsesOff(dir, time.Now())
			if err == nil {
				fmt.Fprintf(out, "Shared networks that this node used, and does not any more: %d.\n", n)
			}
			return err
		})
		if started {
			fmt.Fprintln(out, "The agent runs again.")
		} else if err == nil {
			fmt.Fprintln(out, "The agent was stopped before, and stays so.")
		}
	case "install":
		err = install(ctx, out, s)
	case "uninstall":
		err = uninstall(ctx, out, s)
	case "unit":
		unit := service.UnitFile()
		if second {
			unit = service.DockerUnitFile()
		}
		if third {
			unit = service.UpdateUnitFile()
		}
		_, err = out.Write(unit)
	case "version":
		fmt.Fprintln(out, version)
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
	default:
		fmt.Fprint(errs, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(errs, "nodes-agent:", err)
		return 1
	}
	return 0
}

// caught ends the context at the signals that would end the program. A change of the machine is always brought to its
// end, also when the terminal is gone.
func caught() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
}

func join(url, audience, tokenFile string, in io.Reader, out io.Writer, s service.Service) error {
	if err := s.Possible(); err != nil {
		return err
	}
	_, err := agent.MemoryLimit(s.StateDir())
	joined := err == nil && s.Installed()
	given := os.Getenv(tokenVariable)
	_ = os.Unsetenv(tokenVariable) // no program that is started here gets it
	switch {
	case tokenFile != "":
		f, err := os.Open(tokenFile)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	case given != "":
		in = strings.NewReader(given + "\n")
	case joined:
		fmt.Fprint(out, "This machine is a node already. Enter a new join token to join again,\nor nothing to keep it and only bring the program up to date: ")
	default:
		fmt.Fprint(out, "Join token (from `qits nodes invite`): ")
	}
	// Until here nothing has changed, and Ctrl-C simply ends the program.
	token, err := bufio.NewReader(io.LimitReader(in, 1024)).ReadString('\n')
	ctx, stop := caught()
	defer stop()
	if token = strings.TrimSpace(token); token == "" {
		if joined && tokenFile == "" && given == "" && ignoreEnd(err) == nil {
			return install(ctx, out, s)
		}
		return errors.Join(errors.New("no join token. Nothing was changed. `qits nodes invite --node <this machine>` prints the whole line to paste here"), ignoreEnd(err))
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	compare, err := begin(ctx, strings.TrimSuffix(url, "/"))
	if err != nil {
		return err
	}
	defer compare.stop()
	was := nodeName(s)
	// From the stop on, whatever fails has to bring the old agent back.
	stopped := false
	restore := s.Restart
	var unlock func()
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	before := func() error {
		var err error
		if unlock, err = s.Lock(ctx, busy); err != nil { // the updates of the agent are at it, and nothing has changed yet
			return err
		}
		stopped = true
		if err := s.Stop(); err != nil {
			return err
		}
		if err := compare.keep(s); err != nil || !joined {
			return err
		}
		back, err := s.Backup()
		if err == nil {
			restore = back
		}
		return err
	}
	list, err := agent.Join(ctx, agent.Joining{StateDir: s.StateDir(), ControlFile: s.ControlFile(), URL: strings.TrimSuffix(url, "/"), Audience: audience, Token: token, HTTP: client, Before: before})
	switch {
	case err != nil && !stopped && joined:
		return fmt.Errorf("%w\nThe node goes on as it was", err)
	case err != nil && !stopped:
		return fmt.Errorf("%w\nThis machine is no node", err)
	}
	since := time.Now()
	warning := ""
	if err == nil {
		says := ""
		says, warning = named(list, was)
		fmt.Fprintln(out, says)
		err = s.Install(program)
	}
	const used = "The join token is used: for another try get a new one from `qits nodes invite`"
	switch {
	case err != nil && joined:
		err = restored(err, restore)
		compare.tell(out, s)
		return errors.Join(err, errors.New(used))
	case err != nil:
		left := s.Uninstall()
		compare.tell(out, s)
		if left != nil {
			return fmt.Errorf("%w\nThis machine is no node, and not everything could be taken off again: %w\n%s", err, left, used)
		}
		return fmt.Errorf("%w\nThis machine is no node, and everything was taken off again. %s", err, used)
	}
	unlock()
	sayUpdates(out, s)
	err = verdict(ctx, since, out, s)
	if ctx.Err() == nil {
		compare.tell(out, s)
	}
	if warning != "" {
		fmt.Fprintln(out, warning)
	}
	return err
}

// tokenVariable has the join token in the line that a person pastes.
const tokenVariable = "QITS_NODES_TOKEN"

// restored brings the old agent back after err, and says whether that worked.
func restored(err error, restore func() error) error {
	if again := restore(); again != nil {
		return fmt.Errorf("%w\nTHE AGENT DOES NOT RUN: the old one could not be started again: %w\nTry `sudo systemctl restart nodes-agent`", err, again)
	}
	return fmt.Errorf("%w\nThe old agent was started again: the node goes on as it was", err)
}

// verdict says whether the node works, whose agent started after since.
func verdict(ctx context.Context, since time.Time, out io.Writer, s service.Service) error {
	fmt.Fprintln(out, "The agent was started. Looking for the other nodes, up to a minute ...")
	st := settled(ctx, s, since, time.Minute)
	fmt.Fprintln(out)
	works, says := judge(st)
	if !works && ctx.Err() != nil {
		return errors.New("interrupted. The agent goes on in the background: `sudo nodes-agent status` shows how it does")
	}
	if st != nil {
		show(out, st)
		fmt.Fprintln(out)
	}
	fmt.Fprintln(out, says)
	if !works {
		return errors.New("the node does not work yet. `sudo nodes-agent status` shows when it does, `sudo journalctl -u nodes-agent` why not, and `sudo nodes-agent uninstall` takes everything off again")
	}
	return nil
}

// settled waits until the agent that started at since reaches every node, and gives its last status at the end of
// the time: a node may well be switched off.
func settled(ctx context.Context, s service.Service, since time.Time, patience time.Duration) *agent.Status {
	var last *agent.Status
	for end := since.Add(patience); ; {
		if st, err := read(s.RuntimeDir()); err == nil && !st.WrittenAt.Before(since) {
			last = st
			if st.Service == "ok" && reached(st) == len(st.Names)-1 {
				return last
			}
		}
		if ctx.Err() != nil || time.Now().After(end) {
			return last
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func reached(st *agent.Status) (n int) {
	for _, p := range st.Paths {
		if p.Way != "none" {
			n++
		}
	}
	return n
}

// judge says in a sentence whether the node works.
func judge(st *agent.Status) (bool, string) {
	switch {
	case st == nil:
		return false, "THE AGENT DOES NOT RUN."
	case st.Service != "ok":
		return false, "THE NODE HAS NOT REACHED THE CONTROL SERVICE."
	}
	others, n := len(st.Names)-1, reached(st)
	switch {
	case others <= 0:
		return true, "THIS NODE WORKS. It is the first one: there is nobody to reach yet."
	case n == 0:
		return false, "THIS NODE HAS JOINED, BUT REACHES NO OTHER NODE YET. An admin gives it a way: `qits nodes direct set`, or a gateway."
	case n < others:
		return true, fmt.Sprintf("THIS NODE WORKS. It reaches %d of %d other nodes; those without a path may be switched off.", n, others)
	}
	return true, fmt.Sprintf("THIS NODE WORKS. It reaches all %d other nodes.", others)
}

func ignoreEnd(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func dirs() (state, runtime string) {
	state, runtime = os.Getenv("STATE_DIRECTORY"), os.Getenv("RUNTIME_DIRECTORY") // of systemd
	if state == "" {
		state = "/var/lib/nodes-agent"
	}
	if runtime == "" {
		runtime = "/run/nodes-agent"
	}
	return state, runtime
}

func start(ctx context.Context, log *slog.Logger) error {
	state, runtime := dirs()
	if url := os.Getenv("NODES_AGENT_URL"); url != "" {
		token, err := os.Getenv("NODES_AGENT_TOKEN"), error(nil)
		if file := os.Getenv("NODES_AGENT_TOKEN_FILE"); file != "" {
			var raw []byte
			raw, err = os.ReadFile(file)
			token = string(raw)
		}
		if token = strings.TrimSpace(token); err != nil {
			log.Warn("the file with the join token cannot be read", "error", err)
		} else if token != "" {
			if err := agent.JoinAtStart(ctx, agent.Joining{StateDir: state, URL: strings.TrimSuffix(url, "/"), Token: token}, log); err != nil {
				return err
			}
		}
	}
	log.Info("the agent starts", "version", version, "build", build)
	return agent.Run(ctx, agent.Options{StateDir: state, RuntimeDir: runtime, Version: version, Log: log})
}

func limit(s service.Service) error {
	mib, err := agent.MemoryLimit(s.StateDir())
	if err != nil {
		return err
	}
	return s.Limit(mib)
}

func install(ctx context.Context, out io.Writer, s service.Service) error {
	if err := s.Possible(); err != nil {
		return err
	}
	if _, err := agent.MemoryLimit(s.StateDir()); err != nil {
		return err
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	unlock, err := s.Lock(ctx, busy)
	if err != nil {
		return err
	}
	defer unlock()
	fmt.Fprintf(out, "Installing version %s; connections pause for some seconds.\n", version)
	var restore func() error
	if s.Installed() {
		if restore, err = s.Backup(); err != nil {
			return err
		}
	}
	if _, err := agent.EnsureControl(s.StateDir(), s.ControlFile()); err != nil {
		return err
	}
	since := time.Now()
	if err := s.Install(program); err != nil {
		if restore == nil {
			return fmt.Errorf("%w\nThe agent does not run", err)
		}
		return restored(err, restore)
	}
	unlock() // the third service may go on
	sayUpdates(out, s)
	return verdict(ctx, since, out, s)
}

func uninstall(ctx context.Context, out io.Writer, s service.Service) error {
	docker := s.DockerInstalled()
	// The third service has to end before the lock is taken: it can have it.
	if err := s.StopUpdater(); err != nil {
		return err
	}
	if there(s.Binary()) {
		unlock, err := s.Lock(ctx, busy)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if err := s.Uninstall(); err != nil {
		return err
	}
	fmt.Fprintln(out, "The services, their keys and the program are gone. The others still have this node in their lists: an admin removes it in the control service.")
	if docker {
		fmt.Fprintln(out, "Containers that it started run on, and their volumes are there: `docker ps --filter label=qits.nodes.id` shows them.")
	}
	return nil
}

func read(dir string) (*agent.Status, error) {
	raw, err := statefile.Read(agent.StatusFile(dir), 4<<20)
	if err != nil {
		return nil, err
	}
	st := &agent.Status{}
	return st, json.Unmarshal(raw, st)
}

func status(out, errs io.Writer, s service.Service) int {
	_, runtime := dirs()
	if s.Installed() {
		runtime = s.RuntimeDir()
	}
	st, err := read(runtime)
	defer showContainers(out, s, time.Now()) // whatever becomes of the tunnels
	if err != nil {
		fmt.Fprintln(errs, "nodes-agent: there is no status; does the agent run, and are you root?", err)
		return 1
	}
	if old := time.Since(st.WrittenAt); old > 2*time.Minute {
		fmt.Fprintf(out, "THE AGENT DOES NOT RUN, or hangs: this is from %s ago.\n", old.Round(time.Second))
		show(out, st)
		return 1
	}
	show(out, st)
	if s.Installed() && !surrounded(out, s, st) || st.Refused {
		return 1
	}
	return 0
}

func show(out io.Writer, st *agent.Status) {
	role := "node"
	if st.Gateway {
		role = "gateway"
	}
	fmt.Fprintf(out, "%s  %s  %s  agent %s\ncontrol service: %s\n", st.Node, st.Address, role, st.Version, st.Service)
	if st.Via != "" && st.Service == "ok" {
		fmt.Fprintf(out, "  through the node %s\n", st.Via)
	}
	passes := st.Passes
	if passes == "yes" && look.BlocksForward() {
		passes = "no: ufw closes the port, see below"
	}
	if passes != "" { // an agent of before says nothing
		fmt.Fprintf(out, "other nodes reach it through this one: %s\n", passes)
	}
	if !st.LastContact.IsZero() {
		fmt.Fprintf(out, "last contact: %s\n", st.LastContact.Format(time.RFC3339))
	}
	for _, p := range st.Paths {
		way := p.Way
		if p.Gateway != "" && p.Gateway != p.Peer && st.Names[p.Gateway] != st.Node {
			way += " " + st.Names[p.Gateway]
		}
		fmt.Fprintf(out, "  %-24s %-24s since %s", st.Names[p.Peer], way, p.Since.Format(time.RFC3339))
		if p.Problem != "" {
			fmt.Fprintf(out, "  (%s)", p.Problem)
		}
		fmt.Fprintln(out)
	}
	for _, s := range st.Shares {
		fmt.Fprintf(out, "shares %s: %s, %d services%s\n", s.Subnet, s.State, s.Services, because(s.Problem))
	}
	for _, u := range st.Uses {
		fmt.Fprintf(out, "uses the shared network %s: %s%s\n", u.Subnet, u.State, because(u.Problem))
	}
	if d := st.Devices; d != nil {
		if d.Problem != "" {
			fmt.Fprintf(out, "devices that come in here: %d, BUT %s\n", d.Registered, d.Problem)
		} else {
			fmt.Fprintf(out, "devices that come in here: %d, connected: %d\n", d.Registered, d.Connected)
		}
	}
	if p := st.Proxy; p != nil && p.Problem != "" {
		fmt.Fprintf(out, "proxy for the programs of this machine: not at %s yet: %s\n", p.Address, p.Problem)
	} else if p != nil {
		fmt.Fprintf(out, "proxy for the programs of this machine: %s\n", p.Address)
	}
	c := st.Counts
	fmt.Fprintf(out, "packets: %d sent, %d received, %d forwarded, %d blocked by the allowed ports, %d refused, %d lost\n", c.Sent, c.Received, c.Forwarded, c.Blocked, c.Refused, c.Busy)
	showResources(out, st, time.Now())
}

func because(problem *string) string {
	if problem == nil {
		return ""
	}
	return " (" + *problem + ")"
}

// showResources shows what the agent measured of the machine. An agent of before measures nothing.
func showResources(out io.Writer, st *agent.Status, now time.Time) {
	r := st.Resources
	if r == nil {
		return
	}
	if old := now.Sub(st.MeasuredAt); old > 30*time.Second {
		fmt.Fprintf(out, "measured %s ago:\n", old.Round(time.Second))
	}
	m := r.Memory
	fmt.Fprintf(out, "memory: %s used of %s, %s available\n", bytesOf(m.UsedBytes), bytesOf(m.TotalBytes), bytesOf(m.AvailableBytes))
	busy := "how busy is known after the next sample"
	if r.CPU.BusyPercent != nil {
		busy = fmt.Sprintf("%.1f %% busy", *r.CPU.BusyPercent)
	}
	fmt.Fprintf(out, "processors: %d, %s\n", r.CPU.Cores, busy)
	showLoad(out, r.Load)
	for _, f := range r.FileSystems {
		fmt.Fprintf(out, "  %-24s %s used of %s, %s available\n", f.MountPoint, bytesOf(f.UsedBytes), bytesOf(f.SizeBytes), bytesOf(f.AvailableBytes))
	}
	for _, p := range r.UnmeasurableMountPoints {
		why := "cannot be measured, see the log"
		if slices.Contains(st.Hidden, p) {
			why = "hidden: another mount covers it where the agent runs, so it is not measured"
		}
		fmt.Fprintf(out, "  %-24s %s\n", p, why)
	}
}

// showLoad shows how loaded the machine is, and of what each figure is where that is not the machine.
func showLoad(out io.Writer, l *control.Load) {
	if l == nil {
		return
	}
	of := func(s control.Scope) string {
		switch s {
		case control.OfMachine:
			return ""
		case control.OfUnknown:
			return " (not known whether of a container or its host)"
		}
		return " (of the " + string(s) + ")"
	}
	percent := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return fmt.Sprintf("%.1f %%", *p)
	}
	if a := l.Average; a != nil {
		cpus := ""
		if a.CPUs != nil {
			cpus = fmt.Sprintf(" on %d processors", *a.CPUs)
		}
		fmt.Fprintf(out, "load: %.2f%s%s\n", a.OneMinute, cpus, of(a.Of))
	}
	if l.Seconds == nil {
		return
	}
	if b := l.Busy; b != nil {
		fmt.Fprintf(out, "in the last %d s: processors %.1f %% busy%s\n", *l.Seconds, b.Percent, of(b.Of))
	}
	if w := l.Waiting; w != nil {
		fmt.Fprintf(out, "in the last %d s: work waited for a processor %s of the time, for a disk %s, all of it for a disk %s%s\n",
			*l.Seconds, percent(w.CPUPercent), percent(w.IOPercent), percent(w.AllIOPercent), of(w.Of))
	}
}

// bytesOf is a number of bytes for people, in binary units as df -h counts them.
func bytesOf(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, exp := float64(n), 0
	for value >= unit && exp < 6 {
		value /= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", value, "KMGTPE"[exp-1])
}
