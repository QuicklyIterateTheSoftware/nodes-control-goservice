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
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

// version is set by the build of a release: -ldflags "-X main.version=2026.1224.93000".
var version = "dev"

const usage = `nodes-agent makes this machine a node of the network.

  nodes-agent join --url https://nodes-control.<domain>
        joins, or joins again, and starts the service. It reads the join token from the standard input,
        or from the file of --token-file. A token on the command line would be visible to everybody.
  nodes-agent status
        shows how this node reaches the others. It ends with 1 when something is wrong.
  nodes-agent install
        puts this version of the program in the place of the one that runs.
  nodes-agent uninstall
        removes the service, its keys and the program.
  nodes-agent run
        is what the service does. In a container it is the only command: it joins by itself with
        NODES_AGENT_URL and NODES_AGENT_TOKEN_FILE (or NODES_AGENT_TOKEN), keeps its state in
        /var/lib/nodes-agent, and needs /dev/net/tun and the capability NET_ADMIN.
  nodes-agent version
`

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, service.Service{})) }

func run(args []string, in io.Reader, out, errs io.Writer, s service.Service) int {
	if len(args) == 0 {
		fmt.Fprint(errs, usage)
		return 2
	}
	command, args := args[0], args[1:]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(errs)
	flags.Usage = func() { fmt.Fprint(errs, usage) }
	var url, tokenFile string
	if command == "join" {
		flags.StringVar(&url, "url", "", "")
		flags.StringVar(&tokenFile, "token-file", "", "")
	}
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		if err == nil {
			fmt.Fprint(errs, usage)
		}
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var err error
	switch command {
	case "join":
		err = join(ctx, url, tokenFile, in, out, s)
	case "run":
		err = start(ctx, slog.New(slog.NewTextHandler(errs, nil)))
	case "status":
		return status(out, errs, s)
	case "limit":
		err = limit(s)
	case "install":
		err = install(out, s)
	case "uninstall":
		err = uninstall(out, s)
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

func join(ctx context.Context, url, tokenFile string, in io.Reader, out io.Writer, s service.Service) error {
	if err := s.Possible(); err != nil {
		return err
	}
	if tokenFile != "" {
		f, err := os.Open(tokenFile)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	} else {
		fmt.Fprint(out, "Join token: ")
	}
	token, err := bufio.NewReader(io.LimitReader(in, 1024)).ReadString('\n')
	if token = strings.TrimSpace(token); token == "" {
		return errors.Join(errors.New("no join token"), ignoreEnd(err))
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	l, err := agent.Join(ctx, agent.Joining{StateDir: s.StateDir(), URL: strings.TrimSuffix(url, "/"), Token: token, Before: s.Stop})
	if err != nil {
		if s.Installed() {
			return errors.Join(err, errors.New("nothing has changed on this machine"))
		}
		return err
	}
	if err := s.Install(program); err != nil {
		return err
	}
	fmt.Fprintf(out, "This machine is the node %s with the address %s. `nodes-agent status` shows the paths to the %d others.\n", l.Self, l.Self.Addr, len(l.Peers))
	return nil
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
	return agent.Run(ctx, agent.Options{StateDir: state, RuntimeDir: runtime, Version: version, Log: log})
}

func limit(s service.Service) error {
	mib, err := agent.MemoryLimit(s.StateDir())
	if err != nil {
		return err
	}
	return s.Limit(mib)
}

func install(out io.Writer, s service.Service) error {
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
	if err := s.Install(program); err != nil {
		return err
	}
	fmt.Fprintf(out, "nodes-agent %s runs.\n", version)
	return nil
}

func uninstall(out io.Writer, s service.Service) error {
	if err := s.Possible(); err != nil {
		return err
	}
	if err := s.Uninstall(); err != nil {
		return err
	}
	fmt.Fprintln(out, "The service, its keys and the program are gone. The others still have this node in their lists: an admin removes it in the control service.")
	return nil
}

func status(out, errs io.Writer, s service.Service) int {
	_, runtime := dirs()
	if s.Installed() {
		runtime = s.RuntimeDir()
	}
	raw, err := os.ReadFile(agent.StatusFile(runtime))
	var st agent.Status
	if err == nil {
		err = json.Unmarshal(raw, &st)
	}
	if err != nil {
		fmt.Fprintln(errs, "nodes-agent: there is no status; does the agent run, and are you root?", err)
		return 1
	}
	code := 0
	if old := time.Since(st.WrittenAt); old > 2*time.Minute {
		fmt.Fprintf(out, "THE AGENT DOES NOT RUN, or hangs: this is from %s ago.\n", old.Round(time.Second))
		code = 1
	}
	if st.Refused {
		code = 1
	}
	role := "node"
	if st.Gateway {
		role = "gateway"
	}
	fmt.Fprintf(out, "%s  %s  %s  agent %s\ncontrol service: %s\n", st.Node, st.Address, role, st.Version, st.Service)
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
	c := st.Counts
	fmt.Fprintf(out, "packets: %d sent, %d received, %d forwarded, %d blocked by the allowed ports, %d refused, %d lost\n", c.Sent, c.Received, c.Forwarded, c.Blocked, c.Refused, c.Busy)
	return code
}
