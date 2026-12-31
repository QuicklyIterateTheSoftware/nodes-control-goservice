// Package nodes is the network: its nodes with their keys, addresses and names, the join tokens, and
// what the agents and qits-dns read of it. docs/contract.md says what they rely on.
package nodes

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/terminals"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

// Project is the slug of the project whose names the nodes have.
const Project = "nodes"

// Network is the address range of the nodes.
type Network struct {
	CIDR netip.Prefix
	MTU  int32
}

// Default is the network of the platform.
var Default = Network{CIDR: netip.MustParsePrefix("100.97.0.0/24"), MTU: 1280}

// free is the lowest address no node has.
func (n Network) free(taken map[netip.Addr]bool) (netip.Addr, bool) {
	for a := n.CIDR.Masked().Addr().Next(); n.CIDR.Contains(a); a = a.Next() {
		if !taken[a] && n.CIDR.Contains(a.Next()) { // the last one is the broadcast address
			return a, true
		}
	}
	return netip.Addr{}, false
}

// Refusal is a call that cannot be done as it was asked. Its code is part of the API.
type Refusal struct {
	Code, Message string
	// Conflicts are those of a subnet-conflict.
	Conflicts []apigen.SubnetConflict
	// Node, Nodes and FreeMemoryNeededMb say for a no-space what to wait for.
	Node               string
	Nodes              []string
	FreeMemoryNeededMb *int64
	// Maintenance are the nodes whose maintenance is a reason for a no-space.
	Maintenance []apigen.NodeInMaintenance
}

func (e *Refusal) Error() string { return e.Message }

// The refusals.
var (
	ErrUnknownNode     = refusal("unknown-node", "no such node: its target is not known")
	ErrTokenRefused    = refusal("token-refused", "the join token does not work: make a new one")
	ErrKeyInUse        = refusal("key-in-use", "another node or a device has one of these public keys: make new keys")
	ErrNetworkFull     = refusal("network-full", "the network has no free address")
	ErrSystem          = refusal("system-unavailable", "no node has this name or id, and qits-system cannot be asked now whether a target has it. A new machine needs no target: create its node")
	ErrTooManyGateways = refusal("too-many-gateways", "%d nodes have public addresses already, which is the limit", maxGateways)
)

func refusal(code, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Message: fmt.Sprintf(format, args...)}
}

// NotOutside says why a machine outside cannot join.
func NotOutside(format string, args ...any) *Refusal {
	return refusal("outside-unavailable", format, args...)
}

// Invalid is input that has the wrong form.
func Invalid(format string, args ...any) *Refusal {
	return refusal("invalid-request", format, args...)
}

// Targets are the targets of qits-system.
type Targets interface {
	Targets(ctx context.Context) ([]system.Target, error)
}

// Nodes is the network's state, in the database.
type Nodes struct {
	Pool    *db.Pool
	Targets Targets
	Network Network
	// Domain is the platform's domain, for the full names of endpoints.
	Domain string
	Now    func() time.Time
	Random io.Reader
	Log    *slog.Logger
	// Announce tells the platform of a new suggestion.
	Announce func(context.Context, apigen.Suggestion)
	// Changed gets each telling with what is new, which the live stream does not say. Only the tests set it.
	Changed func(context.Context, []Changes)
	// DeviceRemoved tells the platform of a removed device. After an error it is told again.
	DeviceRemoved func(context.Context, apigen.Device) error
	// Happened tells the platform what happened to a node. After an error it is told again, with the same id.
	Happened func(context.Context, Happening) error
	// Usage passes on what the containers of a node use (nodes-146). nil keeps it to nobody.
	Usage func(context.Context, UsageOf) error
	// EndKey tells the public ingress that a download key has ended; nil tells nobody.
	EndKey func(id string, until time.Time)

	// OrphanVolumesFor is how long the volumes of a container that was given up are kept. 0 is DefaultOrphanVolumesFor.
	OrphanVolumesFor time.Duration
	// RemoveUnused has the agents remove what is unused. Else they only report it.
	RemoveUnused bool
	// UnusedImagesFor is how long something has to be unused before it is due, in whole seconds. 0 is DefaultUnusedImagesFor.
	UnusedImagesFor time.Duration
	// OwnUpdates has the agents update themselves (nodes-17). Else the runners of qits-system do it, and the updaters of the agents are told to wait.
	OwnUpdates bool
	// Core are the swarm services that no allotment holds up (nodes-75).
	Core CoreServices
	// Orchestrator is the service principal (<env>-qits-orchestrator-goservice) allowed to mount cross-project /srv/<project>/<component>/<name> container directories for backup and restore (nodes-164).
	Orchestrator string
	// Personal says that a node is the computer of a person (qits-5485). nil is of a network without any.
	Personal func(store.Node) bool
	// LogWait is how long a question about logs waits for its answer, and the call for a clean-up for the look of the agent. 0 is 20 s.
	LogWait time.Duration

	// MirrorVersion is the release of the mirror that agents run, and MirrorClients makes what they read with. Without the latter no agent gets a mirror to run.
	MirrorVersion string
	MirrorClients MirrorClients
	// LeafIssuer requests signed leaf certificates for the managed backup store host from qits-certificates. Optional.
	LeafIssuer LeafIssuer
	// TrustAnchorsPEM is the platform CA bundle (QITS_TRUST_ANCHORS) delivered to the backup store for mTLS client verification.
	TrustAnchorsPEM string
	// GlancesImage is the pinned image for GLANCES terminals; empty uses config.GlancesImage(Domain).
	GlancesImage string
	// ImagePullTokens commissions and revokes short-lived zero-role registry pull tokens for GLANCES. Optional.
	ImagePullTokens ImagePullTokens
	// Terminals manages live and pending interactive terminal sessions. Initialized by New if nil.
	Terminals *terminals.Manager

	changes  changes
	workload changes // of the wanted lists. The two have nothing to do with each other: neither wakes the other's readers
	live     atomic.Pointer[liveStream]
	use      *useStream
	syncing  sync.Mutex
	pokes    chan struct{}
	stalls   sync.Map // the updates whose standstill was logged

	heard listening // of WatchContacts alone

	ending     sync.Mutex
	endedUntil time.Time // until when TellEnded has told the ended keys

	lastResourcesMu sync.Mutex
	lastResources   map[string]cachedResources
	disks           diskHistory
}

// New makes n ready for use.
func New(n *Nodes) *Nodes {
	n.changes.next, n.workload.next = make(chan struct{}), make(chan struct{})
	n.pokes = make(chan struct{}, 1)
	n.use = newUseStream(n)
	if n.Terminals == nil {
		n.Terminals = terminals.NewManager(terminals.Options{Now: n.Now, Log: n.Log})
	}
	return n
}

// tx is one write. The network's row is locked, so there is no other.
type tx struct {
	*store.Queries
	network  store.Network
	revision int64      // 0 before change
	reported bool       // an agent's report: what it changes can be told later
	workload bool       // it changed the workload too
	ended    []EndedKey // the download keys that end at once, told after the commit
	removals bool       // it removed devices, told after the commit
	happened bool       // it wrote events, told after the commit
}

// change is the revision of this write.
func (t *tx) change(ctx context.Context) (int64, error) {
	if t.revision != 0 {
		return t.revision, nil
	}
	var err error
	t.revision, err = t.BumpRevision(ctx)
	return t.revision, err
}

func (n *Nodes) write(ctx context.Context, do func(*tx) error) error {
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	t := &tx{Queries: store.New(dbtx)}
	if t.network, err = t.LockNetwork(ctx); err != nil {
		return err
	}
	was, err := readSituation(ctx, t.Queries)
	if err != nil {
		return err
	}
	if err := do(t); err != nil {
		return err
	}
	fresh, err := n.resuggest(ctx, t, was)
	if err != nil {
		return err
	}
	changed, err := n.takeUntold(ctx, t.Queries, t.network)
	if err != nil {
		return err
	}
	if err := dbtx.Commit(ctx); err != nil {
		return err
	}
	if t.revision != 0 {
		n.changes.tell()
	}
	if t.workload {
		n.workload.tell()
	}
	n.tellLive()
	n.tellEnded(t.ended)
	for _, suggestion := range fresh {
		n.Announce(ctx, suggestion)
	}
	n.tellOut(ctx, changed)
	if t.removals {
		if err := n.TellRemovals(ctx); err != nil {
			n.Log.WarnContext(ctx, "the removal of a device cannot be told now; KeepTelling tries again", "error", err)
		}
	}
	if t.happened {
		n.tellHappened(ctx)
	}
	return nil
}

// read gives do one consistent view.
func (n *Nodes) read(ctx context.Context, do func(*store.Queries) error) error {
	dbtx, err := n.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // it only read
	return do(store.New(dbtx))
}

// find is a node by its name or id, or by the id of its target in qits-system, which can be another one.
func find(ctx context.Context, q *store.Queries, target string) (store.Node, error) {
	var node store.Node
	var err error
	if id, no := uuid.Parse(target); no == nil {
		if node, err = q.GetNode(ctx, id.String()); errors.Is(err, pgx.ErrNoRows) {
			node, err = q.GetNodeOfSystemTarget(ctx, id.String())
		}
	} else {
		node, err = q.GetNodeByTargetName(ctx, target)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return node, ErrUnknownNode
	}
	return node, err
}

// details are what belongs to the nodes, by node id.
type details struct {
	addresses       map[string][]store.PublicAddress
	ports           map[string][]store.AllowedPort
	tokens          map[string]store.ListJoinTokensRow
	reported        map[string][]store.ReportedAddress
	docker          map[string]store.DockerAgent
	publicEndpoints map[string]store.PublicEndpoint
	windows         map[string]windows
	backupHostID    string
}

func readDetails(ctx context.Context, q *store.Queries) (details, error) {
	d := details{
		addresses:       map[string][]store.PublicAddress{},
		ports:           map[string][]store.AllowedPort{},
		tokens:          map[string]store.ListJoinTokensRow{},
		reported:        map[string][]store.ReportedAddress{},
		docker:          map[string]store.DockerAgent{},
		publicEndpoints: map[string]store.PublicEndpoint{},
	}
	addresses, err := publicAddresses(ctx, q)
	if err != nil {
		return d, err
	}
	for _, a := range addresses {
		d.addresses[a.NodeID] = append(d.addresses[a.NodeID], a)
	}
	ports, err := q.ListAllowedPorts(ctx)
	if err != nil {
		return d, err
	}
	for _, p := range ports {
		d.ports[p.NodeID] = append(d.ports[p.NodeID], p)
	}
	reported, err := q.ListReportedAddresses(ctx)
	if err != nil {
		return d, err
	}
	for _, a := range reported {
		d.reported[a.NodeID] = append(d.reported[a.NodeID], a)
	}
	tokens, err := q.ListJoinTokens(ctx)
	if err != nil {
		return d, err
	}
	for _, t := range tokens {
		d.tokens[t.NodeID] = t
	}
	agents, err := q.ListDockerAgents(ctx)
	for _, a := range agents {
		d.docker[a.NodeID] = a
	}
	if err != nil {
		return d, err
	}
	pes, err := q.ListPublicEndpoints(ctx)
	if err != nil {
		return d, err
	}
	for _, pe := range pes {
		d.publicEndpoints[pe.NodeID] = pe
	}
	if bs, err := q.GetBackupStore(ctx); err == nil {
		d.backupHostID = bs.NodeID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return d, err
	}
	d.windows, err = readWindows(ctx, q)
	return d, err
}

// List is every node.
func (n *Nodes) List(ctx context.Context) ([]apigen.Node, error) {
	out := []apigen.Node{}
	err := n.read(ctx, func(q *store.Queries) error {
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		d, err := readDetails(ctx, q)
		if err != nil {
			return err
		}
		for _, node := range nodes {
			v, err := n.view(node, d)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// Get is one node.
func (n *Nodes) Get(ctx context.Context, target string) (out apigen.Node, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		out, err = n.viewOf(ctx, q, node.ID)
		return err
	})
	return out, err
}

func (n *Nodes) viewOf(ctx context.Context, q *store.Queries, id string) (apigen.Node, error) {
	node, err := q.GetNode(ctx, id)
	if err != nil {
		return apigen.Node{}, err
	}
	d, err := readDetails(ctx, q)
	if err != nil {
		return apigen.Node{}, err
	}
	return n.view(node, d)
}

func (n *Nodes) view(node store.Node, d details) (apigen.Node, error) {
	kind, err := apigen.ParseNodeKind(node.Kind)
	if err != nil {
		return apigen.Node{}, err
	}
	out := apigen.Node{
		ID: node.ID, Kind: kind, Target: node.TargetName, Name: node.Name, NameProblem: nil,
		Address: nil, PublicKey: node.PublicKey, JoinedAt: node.JoinedAt, LastContactAt: node.LastContactAt,
		JoinTokenExpiresAt: nil, PublicAddresses: []apigen.PublicAddress{}, AllowedPorts: []apigen.AllowedPort{},
		MemoryLimitMb: node.MemoryLimitMb, UsableMemoryMb: node.UsableMemoryMb, AllotmentsApply: node.AllotmentsApply, Maintenance: d.windows[node.ID].at(n.Now()).view(),
		Health: healthOf(d.docker[node.ID].Health, d.docker[node.ID].HealthSince),
		Proxy:  node.Proxy, Report: nil,
		Capabilities: apigen.NodeCapabilities{Gateway: false, Docker: false, DockerSwarm: apigen.DockerSwarmNone, DockerReportedAt: nil, Kvm: false, Architecture: ""},
		Backup:       apigen.NodeBackup{Store: d.backupHostID == node.ID, RestoreTest: node.RestoreTest},
	}
	if isPublicEndpoint(node) {
		if pe, ok := d.publicEndpoints[node.ID]; ok {
			status := &apigen.PublicEndpointStatus{
				ManagementPort:  pe.ManagementPort,
				CertFingerprint: pe.CertFingerprint,
				PinnedAt:        pe.PinnedAt,
				EnrollExpiresAt: nil,
				PinnedVersion:   nil,
			}
			if pe.CertFingerprint == nil && pe.EnrollExpiresAt != nil && n.Now().Before(*pe.EnrollExpiresAt) {
				status.EnrollExpiresAt = pe.EnrollExpiresAt
				status.PinnedVersion = pe.PinnedVersion
			}
			out.PublicEndpoint = status
		}
	}
	if node.NameProblem != nil {
		problem, err := apigen.ParseNameProblem(*node.NameProblem)
		if err != nil {
			return out, err
		}
		out.NameProblem = &problem
	}
	if node.Address != nil {
		address := node.Address.String()
		out.Address = &address
	}
	if t, ok := d.tokens[node.ID]; ok && t.UsedAt == nil && n.Now().Before(t.ExpiresAt) {
		out.JoinTokenExpiresAt = &t.ExpiresAt
	}
	for _, a := range d.addresses[node.ID] {
		out.PublicAddresses = append(out.PublicAddresses, apigen.PublicAddress{Address: a.Address.String(), Port: a.Port})
	}
	if node.ReportedAt != nil {
		out.Report = &apigen.NodeReport{ReportedAt: *node.ReportedAt, AgentVersion: *node.AgentVersion, Port: *node.ListenPort, Wsl2Nat: node.Wsl2Nat, Addresses: []apigen.ReportedAddress{}, Proxy: nil}
		if node.ProxyProblem != nil {
			out.Report.Proxy = &apigen.ReportedProxy{Problem: nil}
			if *node.ProxyProblem != "" {
				out.Report.Proxy.Problem = node.ProxyProblem
			}
		}
		for _, a := range d.reported[node.ID] {
			kind, err := apigen.ParseAddressKind(a.Kind)
			if err != nil {
				return out, err
			}
			out.Report.Addresses = append(out.Report.Addresses, apigen.ReportedAddress{Address: a.Address.String(), Interface: a.Interface, Kind: kind})
		}
	}
	if out.Capabilities, err = capabilities(node, d); err != nil {
		return out, err
	}
	out.AllowedPorts, err = portsOf(d.ports[node.ID])
	return out, err
}

func portsOf(ports []store.AllowedPort) ([]apigen.AllowedPort, error) {
	out := []apigen.AllowedPort{}
	for _, p := range ports {
		protocol, err := apigen.ParseProtocol(p.Protocol)
		if err != nil {
			return out, err
		}
		out = append(out, apigen.AllowedPort{Protocol: protocol, Port: p.Port})
	}
	return out, nil
}

// changeNode is a write that ends with the node as it is then.
func (n *Nodes) changeNode(ctx context.Context, target string, do func(*tx, store.Node) error) (out apigen.Node, err error) {
	err = n.write(ctx, func(t *tx) error {
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if err := do(t, node); err != nil {
			return err
		}
		out, err = n.viewOf(ctx, t.Queries, node.ID)
		return err
	})
	return out, err
}

// Remove takes a node out of the network. Its public addresses stay: they are the machine's. So do its
// direct connections and the network that it shares, which work again when it is back.
func (n *Nodes) Remove(ctx context.Context, target, by string) (apigen.Node, error) {
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if err := t.lockWorkload(ctx); err != nil {
			return err
		}
		if err := n.endKey(ctx, t, node.ID, 0); err != nil {
			return err
		}
		if err := t.DeleteJoinToken(ctx, node.ID); err != nil {
			return err
		}
		if err := t.DeleteAllowedPorts(ctx, node.ID); err != nil {
			return err
		}
		if err := t.forget(ctx, node.ID); err != nil {
			return err
		}
		if err := t.DeleteShareUsesOf(ctx, node.ID); err != nil { // another trial has to show that the machine that comes can do it
			return err
		}
		if err := t.DeleteShareUseAutosOf(ctx, node.ID); err != nil {
			return err
		}
		if node.Address != nil {
			if _, err := t.change(ctx); err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "a node is removed", "node", node.ID, "target", node.TargetName, "address", node.Address, "by", by)
		}
		if err := t.tell(ctx, changeRemoved, node.ID); err != nil {
			return err
		}
		if err := n.loseEntrance(ctx, t, node, lostRemoved); err != nil {
			return err
		}
		if err := t.LeaveNode(ctx, node.ID); err != nil {
			return err
		}
		// After the node's row is written: a call of its agent that stored its values meanwhile has ended by then.
		if err := t.DeleteNodeResources(ctx, node.ID); err != nil {
			return err
		}
		return n.dockerAway(ctx, t, node.ID)
	})
}

const (
	maxAllowedPorts    = 64
	maxPublicAddresses = 8
	// maxNames is qits-dns's limit for one name source. An answer beyond it would freeze every name.
	maxNames = 300
	// maxGateways keeps the names of a full network below it: 254 nodes and these.
	maxGateways = maxNames - 254
)

// PutAllowedPorts replaces what the other nodes may open on a node.
func (n *Nodes) PutAllowedPorts(ctx context.Context, target string, ports []apigen.AllowedPort, by string) (apigen.Node, error) {
	if len(ports) > maxAllowedPorts {
		return apigen.Node{}, Invalid("%d ports, more than %d", len(ports), maxAllowedPorts)
	}
	seen := map[apigen.AllowedPort]bool{}
	for _, p := range ports {
		if p.Protocol.IsZero() {
			return apigen.Node{}, Invalid("a protocol is missing: tcp or udp")
		}
		if err := validPort(p.Port); err != nil {
			return apigen.Node{}, err
		}
		if seen[p] {
			return apigen.Node{}, Invalid("%d/%s is listed twice", p.Port, p.Protocol)
		}
		seen[p] = true
	}
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if _, err := t.change(ctx); err != nil {
			return err
		}
		if err := t.DeleteAllowedPorts(ctx, node.ID); err != nil {
			return err
		}
		for _, p := range ports {
			if err := t.InsertAllowedPort(ctx, store.InsertAllowedPortParams{NodeID: node.ID, Protocol: p.Protocol.String(), Port: p.Port}); err != nil {
				return err
			}
		}
		n.Log.InfoContext(ctx, "the allowed ports of a node are replaced", "node", node.ID, "target", node.TargetName, "ports", len(ports), "by", by)
		return t.tell(ctx, changeSettings, node.ID)
	})
}

// The memory of an agent, in MiB.
const (
	minMemory = 64
	maxMemory = 4096
)

func validMemory(mb int32) error {
	if mb < minMemory || mb > maxMemory {
		return Invalid("memoryLimitMb is %d, not %d to %d", mb, minMemory, maxMemory)
	}
	return nil
}

// PutMemoryLimit says how much memory a node's agent may use.
func (n *Nodes) PutMemoryLimit(ctx context.Context, target string, mb int32, by string) (apigen.Node, error) {
	if err := validMemory(mb); err != nil {
		return apigen.Node{}, err
	}
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if _, err := t.change(ctx); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the memory limit of a node is set", "node", node.ID, "target", node.TargetName, "mb", mb, "by", by)
		if err := t.SetMemoryLimit(ctx, store.SetMemoryLimitParams{ID: node.ID, MemoryLimitMb: mb}); err != nil {
			return err
		}
		return t.tell(ctx, changeSettings, node.ID)
	})
}

// PutProxy switches the proxy for the programs of a machine.
func (n *Nodes) PutProxy(ctx context.Context, target string, on bool, by string) (apigen.Node, error) {
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if node.Proxy == on {
			return nil
		}
		if _, err := t.change(ctx); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the proxy of a node is switched", "node", node.ID, "target", node.TargetName, "on", on, "by", by)
		if err := t.SetProxy(ctx, store.SetProxyParams{ID: node.ID, Proxy: on}); err != nil {
			return err
		}
		return t.tell(ctx, changeSettings, node.ID)
	})
}

func validPort(port int32) error {
	if port < 1 || port > 65535 {
		return Invalid("%d is no port", port)
	}
	return nil
}

var shared = netip.MustParsePrefix("100.64.0.0/10")

func isPublic(a netip.Addr) bool { return a.IsGlobalUnicast() && !a.IsPrivate() && !shared.Contains(a) }

// publicAddress reads an address that the internet can reach.
func publicAddress(raw string) (netip.Addr, error) {
	a, err := netip.ParseAddr(raw)
	if err != nil || a.Zone() != "" || a.Is4In6() {
		return a, Invalid("%.80q is no address", raw)
	}
	if !isPublic(a) {
		return a, Invalid("%s is no public address", a)
	}
	return a, nil
}

// PutPublicAddresses replaces the recorded public addresses of a node.
func (n *Nodes) PutPublicAddresses(ctx context.Context, target string, addresses []apigen.PublicAddress, by string) (apigen.Node, error) {
	if len(addresses) > maxPublicAddresses {
		return apigen.Node{}, Invalid("%d addresses, more than %d", len(addresses), maxPublicAddresses)
	}
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		rows := make([]store.InsertPublicAddressParams, 0, len(addresses))
		if isPublicEndpoint(node) {
			if len(addresses) == 0 {
				return Invalid("a public-endpoint must have 1 to %d public IPv4 addresses", maxPublicAddresses)
			}
			for _, a := range addresses {
				if a.Port != nil {
					return Invalid("public-endpoint addresses do not take a port")
				}
				address, err := publicIPv4(a.Address)
				if err != nil {
					return err
				}
				if slices.ContainsFunc(rows, func(r store.InsertPublicAddressParams) bool { return r.Address == address }) {
					return Invalid("%s is listed twice", address)
				}
				rows = append(rows, store.InsertPublicAddressParams{NodeID: node.ID, Address: address, Port: nil})
			}
		} else {
			for _, a := range addresses {
				address, err := publicAddress(a.Address)
				if err != nil {
					return err
				}
				if a.Port == nil {
					return Invalid("port is required for an ordinary node")
				}
				if err := validPort(*a.Port); err != nil {
					return err
				}
				if addresses[0].Port != nil && *a.Port != *addresses[0].Port {
					return Invalid("a node listens on one port, not on %d and %d", *addresses[0].Port, *a.Port)
				}
				if slices.ContainsFunc(rows, func(r store.InsertPublicAddressParams) bool { return r.Address == address }) {
					return Invalid("%s is listed twice", address)
				}
				port := *a.Port
				rows = append(rows, store.InsertPublicAddressParams{NodeID: node.ID, Address: address, Port: &port})
			}
		}
		before, err := t.ListPublicAddresses(ctx)
		if err != nil {
			return err
		}
		others := map[string]bool{}
		for _, a := range before {
			others[a.NodeID] = true
		}
		delete(others, node.ID)
		if len(rows) > 0 && len(others) >= maxGateways {
			return ErrTooManyGateways
		}
		if err := t.touch(ctx, node.ID); err != nil {
			return err
		}
		if err := t.DeletePublicAddresses(ctx, node.ID); err != nil {
			return err
		}
		for _, row := range rows {
			if err := t.InsertPublicAddress(ctx, row); err != nil {
				return err
			}
		}
		n.Log.InfoContext(ctx, "the public addresses of a node are replaced", "node", node.ID, "target", node.TargetName, "addresses", len(rows), "by", by)
		return t.tell(ctx, changeSettings, node.ID)
	})
}

// validKey reports whether key is 32 bytes in base64, as wg prints a public key.
func validKey(key string) bool {
	raw, err := base64.StdEncoding.Strict().DecodeString(key)
	return err == nil && len(raw) == 32 && len(key) == 44
}

var errKey = Invalid("publicKey and signingKey are 44 characters of base64 each")

// Names is what qits-dns reads: every name of the nodes, relative to the project's domain.
func (n *Nodes) Names(ctx context.Context) ([]apigen.Name, error) {
	out := []apigen.Name{}
	err := n.read(ctx, func(q *store.Queries) error {
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		dialled, err := publicAddresses(ctx, q)
		if err != nil {
			return err
		}
		public := map[string][]string{}
		for _, a := range dialled {
			public[a.NodeID] = append(public[a.NodeID], a.Address.String())
		}
		for _, node := range nodes {
			if node.Name == nil {
				continue
			}
			if node.Address != nil {
				out = append(out, apigen.Name{Name: *node.Name, Exposure: apigen.NameExposurePrivate,
					Target: apigen.NameTarget{Addresses: []string{node.Address.String()}}})
			}
			if len(public[node.ID]) > 0 {
				out = append(out, apigen.Name{Name: "public." + *node.Name, Exposure: apigen.NameExposurePublic,
					Target: apigen.NameTarget{Addresses: public[node.ID]}})
			}
		}
		return nil
	})
	return out, err
}

func (n *Nodes) now() time.Time { return n.Now().UTC().Truncate(time.Microsecond) }

func byAddress(a, b store.Node) int { return a.Address.Compare(*b.Address) }

func orNone(s *string) string { return cmp.Or(deref(s), "none") }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
