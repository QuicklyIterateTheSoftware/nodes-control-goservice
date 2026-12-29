package nodes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/config"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/nodes-control-goservice/internal/terminals"
)

// TokenSource returns short-lived platform service tokens (satisfied by *auth.ClientCredentials).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Terminal refusals.
var (
	ErrUnknownTerminal      = refusal("unknown-terminal", "no such live terminal")
	ErrContainerNotRunning  = refusal("container-not-running", "the container is not running")
	ErrTerminalLimitReached = refusal("terminal-limit-reached", "too many open terminals")
	ErrTerminalUnavailable  = refusal("terminal-unavailable", "the terminal could not be started")
	ErrTerminalAgentTooOld  = refusal("agent-too-old", "the agent of this node has no terminal ability: update it first")
)

func (n *Nodes) glancesImage() string {
	if n.GlancesImage != "" {
		return n.GlancesImage
	}
	return config.GlancesImage(n.Domain)
}

// WakeTerminals wakes all waiting WantedList long-polls so agents immediately pick up or drop WantedTerminals.
func (n *Nodes) WakeTerminals() { n.workload.tell() }

// OpenTerminal validates the request, resolves the target node (and container for EXEC),
// and opens an interactive terminal session through the node's docker agent.
func (n *Nodes) OpenTerminal(ctx context.Context, target string, req apigen.TerminalRequest, createdBy string) (apigen.Terminal, bool, error) {
	if req.Kind.IsZero() {
		return apigen.Terminal{}, false, Invalid("kind is required: EXEC or GLANCES")
	}

	var (
		node      store.Node
		agent     store.DockerAgent
		container *apigen.TerminalContainer
		wanted    apigen.WantedTerminal
		shellPtr  *string
	)

	termID, err := n.newID()
	if err != nil {
		return apigen.Terminal{}, false, err
	}
	wanted.ID = termID
	wanted.Kind = req.Kind

	err = n.read(ctx, func(q *store.Queries) error {
		var err error
		node, err = find(ctx, q, target)
		if err != nil {
			return err
		}
		agent, err = q.GetDockerAgent(ctx, node.ID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (agent.DockerVersion == nil || !fresh(agent.LastCallAt, n.now()))) {
			return ErrNodeAway
		}
		if err != nil {
			return err
		}
		if !slices.Contains(agent.Abilities, "terminal") {
			return ErrTerminalAgentTooOld
		}

		switch req.Kind {
		case apigen.TerminalKindExec:
			ref := strings.TrimSpace(req.Container)
			if ref == "" {
				return Invalid("container is required for an EXEC terminal")
			}
			sh := strings.ToLower(strings.TrimSpace(req.Shell))
			if sh == "" {
				sh = "sh"
			}
			if sh != "bash" && sh != "sh" {
				return Invalid("shell must be bash or sh")
			}
			shellPtr = &sh
			wanted.Shell = &sh

			ctr, agentRef, err := resolveExecContainer(ctx, q, node.ID, agent.SwarmNodeID, ref)
			if err != nil {
				return err
			}
			container = ctr
			wanted.Container = &agentRef

		case apigen.TerminalKindGlances:
			if strings.TrimSpace(req.Container) != "" || strings.TrimSpace(req.Shell) != "" {
				return Invalid("container and shell are only allowed for EXEC terminals")
			}
			img := n.glancesImage()
			wanted.Image = &img

		default:
			return Invalid("kind must be EXEC or GLANCES")
		}
		return nil
	})
	if err != nil {
		return apigen.Terminal{}, false, err
	}

	// For GLANCES, seal a short-lived registry pull login for the node's agent if Tokens and sealingKey are available.
	if req.Kind == apigen.TerminalKindGlances && n.Tokens != nil && agent.SealingKey != nil && *agent.SealingKey != "" {
		if tok, err := n.Tokens.Token(ctx); err != nil {
			n.Log.WarnContext(ctx, "could not obtain registry token for glances pull; continuing without login", "node", node.ID, "error", err)
		} else if tok != "" {
			closed, err := closeFor(n.Random, *agent.SealingKey, struct {
				RegistryLogin apigen.ContainerRegistryLogin `json:"registryLogin"`
			}{RegistryLogin: apigen.ContainerRegistryLogin{Username: "oauth2", Password: tok}})
			if err != nil {
				n.Log.WarnContext(ctx, "could not seal registry login for glances pull", "node", node.ID, "error", err)
			} else {
				encoded := base64.StdEncoding.EncodeToString(closed.box)
				wanted.Sealed = &encoded
				wanted.SealedFor = closed.key
			}
		}
	}

	view, freshSession, err := n.Terminals.Open(ctx, terminals.OpenRequest{
		ID:        termID,
		NodeID:    node.ID,
		NodeName:  node.TargetName,
		Kind:      req.Kind,
		Container: container,
		Shell:     shellPtr,
		Wanted:    wanted,
		CreatedBy: createdBy,
	}, n.WakeTerminals)
	if err != nil {
		switch {
		case errors.Is(err, terminals.ErrLimitReached):
			return apigen.Terminal{}, false, refusal(ErrTerminalLimitReached.Code, "%s", err.Error())
		case errors.Is(err, terminals.ErrUnavailable):
			return apigen.Terminal{}, false, refusal(ErrTerminalUnavailable.Code, "%s", err.Error())
		default:
			return apigen.Terminal{}, false, err
		}
	}
	return view, freshSession, nil
}

// resolveExecContainer resolves ref to a running platform container on nodeID:
// either a managed container (by UUID or Docker ID from inspect) or a platform Swarm task container (by Docker ID).
func resolveExecContainer(ctx context.Context, q *store.Queries, nodeID string, swarmNodeID *string, ref string) (*apigen.TerminalContainer, string, error) {
	containers, err := q.ListContainersOf(ctx, nodeID)
	if err != nil {
		return nil, "", err
	}
	reported, err := q.ListReportedContainersOf(ctx, nodeID)
	if err != nil {
		return nil, "", err
	}
	repByID := map[string]store.ReportedContainer{}
	for _, rc := range reported {
		repByID[rc.ID] = rc
	}
	inspects, err := q.ListInspectsOf(ctx, nodeID)
	if err != nil {
		return nil, "", err
	}
	inspectIDByUUID := map[string]string{}
	inspectNameByUUID := map[string]string{}
	for _, ins := range inspects {
		var doc struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		}
		if json.Unmarshal(ins.Document, &doc) == nil {
			inspectIDByUUID[ins.ID] = doc.ID
			inspectNameByUUID[ins.ID] = strings.TrimPrefix(doc.Name, "/")
		}
	}

	// 1. Check managed containers on this node (match by managed UUID or reported Docker ID).
	for _, c := range containers {
		if c.Wanted == apigen.ContainerWantedEnded.String() {
			continue
		}
		dockerID := inspectIDByUUID[c.ID]
		if c.ID != ref && (dockerID == "" || dockerID != ref) {
			continue
		}
		rc, hasReport := repByID[c.ID]
		if !hasReport || rc.State != apigen.ReportedContainerStateRunning.String() {
			return nil, "", ErrContainerNotRunning
		}
		name := inspectNameByUUID[c.ID]
		if name == "" {
			name = c.Consumer
			if name == "" {
				name = c.ID
			}
		}
		return &apigen.TerminalContainer{ID: c.ID, Name: name}, c.ID, nil
	}

	// 2. Check Swarm task containers on this node.
	taskContainers, err := q.ListTaskContainersOf(ctx, nodeID)
	if err != nil {
		return nil, "", err
	}
	for _, tc := range taskContainers {
		if tc.ID != ref {
			continue
		}
		// Verify the task belongs to a platform service on this swarm when swarm info is available.
		svcName, platformTask := findPlatformTaskService(ctx, q, nodeID, tc.Task)
		if !platformTask {
			return nil, "", ErrUnknownContainer
		}
		if tc.State != "running" {
			return nil, "", ErrContainerNotRunning
		}
		name := svcName
		if name == "" {
			name = tc.Task
		}
		return &apigen.TerminalContainer{ID: tc.ID, Name: name}, tc.ID, nil
	}

	return nil, "", ErrUnknownContainer
}

func findPlatformTaskService(ctx context.Context, q *store.Queries, nodeID, taskID string) (string, bool) {
	swarm, err := q.GetSwarmOf(ctx, nodeID)
	if err != nil {
		return "", false
	}
	reported, err := q.ListReportedServicesOf(ctx, swarm.ID)
	if err != nil {
		return "", false
	}
	for _, rs := range reported {
		var tasks []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(rs.Tasks, &tasks) == nil {
			for _, tk := range tasks {
				if tk.ID == taskID {
					return rs.Name, true
				}
			}
		}
	}
	return "", false
}

// ListTerminals returns all live terminal sessions, optionally filtered to target node.
func (n *Nodes) ListTerminals(ctx context.Context, target string) (apigen.TerminalList, error) {
	nodeID := ""
	if target != "" {
		err := n.read(ctx, func(q *store.Queries) error {
			node, err := find(ctx, q, target)
			if err != nil {
				return err
			}
			nodeID = node.ID
			return nil
		})
		if err != nil {
			return apigen.TerminalList{}, err
		}
	}
	return apigen.TerminalList{Terminals: n.Terminals.List(nodeID)}, nil
}

// GetTerminal returns one live terminal session by id.
func (n *Nodes) GetTerminal(id string) (apigen.Terminal, error) {
	sess, ok := n.Terminals.Get(id)
	if !ok {
		return apigen.Terminal{}, ErrUnknownTerminal
	}
	return sess.View(), nil
}

// CloseTerminal closes a live terminal session by id.
func (n *Nodes) CloseTerminal(id string) error {
	if !n.Terminals.Close(id) {
		return ErrUnknownTerminal
	}
	return nil
}

// ServeTerminalWebSocket upgrades a browser WebSocket connection for terminal id.
func (n *Nodes) ServeTerminalWebSocket(w http.ResponseWriter, r *http.Request, id string) {
	n.Terminals.ServeWebSocket(w, r, id, n.Domain)
}

// ServeAgentTerminal bridges the agent's outbound HTTP/2 stream for terminal id.
func (n *Nodes) ServeAgentTerminal(w http.ResponseWriter, r *http.Request, agent Agent, terminalID string) bool {
	return n.Terminals.HandleAgentStream(w, r, agent.id, terminalID, n.WakeTerminals)
}
