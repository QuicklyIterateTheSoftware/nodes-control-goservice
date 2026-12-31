package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/backupstore"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/cleanup"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/managed"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/mirror"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/relays"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/runner"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/services"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/subnets"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/terminals"
	containerusage "qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/usage"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

// startDocker is the second process. It finds the first one's files where systemd has them.
func startDocker(ctx context.Context, log *slog.Logger, s service.Service) error {
	log.Info("the agent for containers starts", "version", version, "build", build)
	return containers.Run(ctx, dockerOptions(log, s))
}

func dockerOptions(log *slog.Logger, s service.Service) containers.Options {
	controlFile := s.ControlFile()
	if dir := os.Getenv("CONFIGURATION_DIRECTORY"); dir != "" {
		controlFile = agent.ControlFile(dir)
	}
	return containers.Options{
		StateDir:      cmp.Or(os.Getenv("STATE_DIRECTORY"), s.DockerStateDir()),
		RuntimeDir:    cmp.Or(os.Getenv("RUNTIME_DIRECTORY"), s.DockerRuntimeDir()),
		AgentStateDir: s.StateDir(), AgentRuntimeDir: s.RuntimeDir(),
		ControlFile: controlFile,
		Version:     version, Log: log, HTTP: client, Loop: containers.Join(runner.New(runner.Options{}), services.New(services.Options{}), subnets.New(subnets.Options{}), relays.New(relays.Options{}), cleanup.New(cleanup.Options{}), mirror.New(mirror.Options{}), managed.New(managed.Options{}), terminals.New(terminals.Options{}), containerusage.New(containerusage.Options{}), backupstore.New(backupstore.Options{})),
	}
}

// showContainers shows how the second process does. Nothing of it is a fault of the node.
func showContainers(out io.Writer, s service.Service, now time.Time) {
	st, err := containers.ReadStatus(s.DockerRuntimeDir())
	switch {
	case errors.Is(err, fs.ErrPermission):
		fmt.Fprintln(out, "containers: only root sees how the service for them does")
		return
	case err != nil && !s.DockerInstalled():
		fmt.Fprintln(out, "containers: this node runs none, the service for them is not installed. `sudo nodes-agent install` installs it")
		return
	case err != nil:
		fmt.Fprintln(out, "containers: the service for them does not run: sudo journalctl -u nodes-agent-docker")
		return
	}
	old := now.Sub(st.WrittenAt)
	if old > 2*time.Minute {
		fmt.Fprintf(out, "containers: the service for them DOES NOT RUN, or hangs: this is from %s ago\n", old.Round(time.Second))
	} else {
		fmt.Fprintf(out, "containers: agent %s\n", st.Version)
	}
	line := func(name, text string) { fmt.Fprintf(out, "  %-24s %s\n", name, text) }
	if st.Docker == "" {
		line("docker", "does not answer, or is not there")
	} else {
		line("docker", fmt.Sprintf("%s, swarm: %s", st.Docker, cmp.Or(st.Swarm, "none")))
	}
	if st.SwarmRange != "" {
		line("swarm range", st.SwarmRange)
	}
	line("running", fmt.Sprintf("%d of %d", st.Running, st.Wanted))
	switch {
	case st.Swarm != "manager":
	case st.ServicesRunning == nil:
		line("services", fmt.Sprintf("the swarm does not answer; %d are wanted", st.Services))
	default:
		line("services", fmt.Sprintf("%d of %d", *st.ServicesRunning, st.Services))
	}
	if st.Relay != "" {
		line("relay", st.Relay)
	}
	if c := st.Cleanup; c != nil {
		looked := "has not looked yet"
		if !c.LookedAt.IsZero() {
			looked = "last looked " + c.LookedAt.Format(time.RFC3339)
		}
		things := "things"
		if c.Removed == 1 {
			things = "thing"
		}
		line("cleanup", fmt.Sprintf("%s; removed %d %s in the last 30 days, which freed %s", looked, c.Removed, things, bytesOf(c.FreedBytes)))
	}
	line("control service", cmp.Or(st.Service, "not asked yet"))
	if !st.LastContact.IsZero() {
		line("last contact", st.LastContact.Format(time.RFC3339))
	}
}
