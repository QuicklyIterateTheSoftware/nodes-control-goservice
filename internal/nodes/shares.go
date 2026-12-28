package nodes

import (
	"cmp"
	"context"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The refusals of shared networks.
var (
	ErrNoShare    = refusal("no-share", "the node shares no network")
	ErrShareInUse = refusal("share-in-use", "a node or the devices use the shared network: switch all of them off first, and the entrance. Until then only ports can be added, and dns be set or replaced")
	ErrNoTrial    = refusal("no-passed-trial", "on needs a trial that has passed and still runs: begin one, and wait until the node reports that it passed")
	ErrAlreadyOn  = refusal("already-on", "the node uses the network already: a trial would end that. Switch it off first")
	errNoSetting  = Invalid("state is missing: off, trial or on")
)

const (
	// The agents check these two again, so that a fault here cannot take all of a machine's traffic.
	minShareBits = 16
	maxShareBits = 28

	maxSharePorts    = 16
	defaultSharePort = 443

	defaultTrial = 600
	minTrial     = 60
	maxTrial     = 3600
	// trialGrace is for how long after its time a trial is still in the peer list. The agent counts from when it began, and ends
	// it by itself. One that has lost what it knew of it must not begin it again much later.
	trialGrace = 5 * time.Minute

	// The bounds of an upload limit are those of qits-network-access. A lower one would keep many connections waiting for minutes.
	minUploadMbit    = 10
	maxUploadMbit    = 10000
	maxUploadSeconds = 86400
)

var (
	networkName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`) // Docker's own rule
	dnsName     = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_.-]{0,62})$`)
)

// shareable are the private ranges without that of the VPNs, 100.64.0.0/10.
var shareable = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}

// wantedShare is what somebody asks for, checked.
func wantedShare(r apigen.ShareRequest) (out store.PutShareParams, _ error) {
	p, err := netip.ParsePrefix(r.Subnet)
	switch {
	case !networkName.MatchString(r.Network):
		return out, Invalid("%.80q is no name of a Docker network", r.Network)
	case err != nil || !p.Addr().Is4() || p.String() != r.Subnet:
		return out, Invalid("%.80q is no IPv4 subnet such as 172.20.0.0/20", r.Subnet)
	case p != p.Masked():
		return out, Invalid("%s has bits of a host: the subnet is %s", p, p.Masked())
	case !inside(p, shareable):
		return out, Invalid("%s is not in 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16", p)
	case p.Bits() < minShareBits || p.Bits() > maxShareBits:
		return out, Invalid("%s is not between /%d and /%d", p, minShareBits, maxShareBits)
	case len(r.Ports) > maxSharePorts:
		return out, Invalid("%d ports, more than %d", len(r.Ports), maxSharePorts)
	}
	ports := slices.Clone(r.Ports)
	if ports == nil {
		ports = []int32{defaultSharePort}
	}
	if len(ports) == 0 {
		return out, Invalid("ports is empty: leave it out for %d", defaultSharePort)
	}
	for _, port := range ports {
		if err := validPort(port); err != nil {
			return out, err
		}
	}
	slices.Sort(ports)
	if r.Dns != nil {
		at, err := splitService(*r.Dns)
		if err != nil {
			return out, err
		}
		r.Dns = &at
	}
	return store.PutShareParams{Network: r.Network, Subnet: p, Ports: slices.Compact(ports), Dns: r.Dns}, nil
}

func splitService(raw string) (string, error) {
	name, text, _ := strings.Cut(raw, ":")
	port, err := strconv.ParseUint(text, 10, 16)
	if err != nil || port == 0 || !dnsName.MatchString(name) {
		return "", Invalid("dns is %.80q, and not a service with its port such as dns:53", raw)
	}
	return name + ":" + strconv.FormatUint(port, 10), nil
}

// readShares are all shares and their uses.
func readShares(ctx context.Context, q *store.Queries) (shares []store.NodeShare, uses []store.ShareUse, err error) {
	if shares, err = q.ListShares(ctx); err != nil {
		return nil, nil, err
	}
	uses, err = q.ListShareUses(ctx)
	return shares, uses, err
}

func shareOf(shares []store.NodeShare, node string) *store.NodeShare {
	for i := range shares {
		if shares[i].NodeID == node {
			return &shares[i]
		}
	}
	return nil
}

// overlapping are the networks of the other nodes, and the other shares, that a share overlaps with. Its own network is none, which
// every machine of the swarm has.
func (m subnetMap) overlapping(s store.NodeShare, shares []store.NodeShare) []apigen.SubnetConflict {
	first := func(s store.NodeShare) apigen.SubnetUse {
		return apigen.SubnetUse{Kind: apigen.SubnetKindShare, Subnet: s.Subnet.String(), Name: &s.Network, Nodes: append([]apigen.NodeRef{}, m.ref(s.NodeID)...)}
	}
	out, swarm := []apigen.SubnetConflict{}, ""
	for _, n := range m.nodes {
		if n.ref.ID == s.NodeID {
			swarm = n.swarm
		}
	}
	add := func(n subnetNode, kind apigen.SubnetKind, name, text string) {
		if p, err := netip.ParsePrefix(text); err == nil && p.Overlaps(s.Subnet) {
			out = append(out, apigen.SubnetConflict{First: first(s), Second: apigen.SubnetUse{Kind: kind, Subnet: p.String(), Name: &name, Nodes: []apigen.NodeRef{n.ref}}})
		}
	}
	for _, n := range m.nodes {
		for _, network := range n.networks {
			if network.Name == s.Network && network.Scope == swarmScope && (n.ref.ID == s.NodeID || swarm != "" && n.swarm == swarm) {
				continue
			}
			for _, text := range network.Subnets {
				add(n, apigen.SubnetKindNetwork, network.Name, text)
			}
		}
		for _, l := range n.local {
			add(n, apigen.SubnetKindLocalNetwork, l.Interface, l.Subnet)
		}
	}
	for _, other := range shares {
		if other.NodeID != s.NodeID && other.Subnet.Overlaps(s.Subnet) {
			out = append(out, apigen.SubnetConflict{First: first(s), Second: first(other)})
		}
	}
	return out
}

func (f *subnetFacts) viewShare(s store.NodeShare, now time.Time, shares []store.NodeShare, uses []store.ShareUse) (out apigen.Share, err error) {
	out = apigen.Share{Node: f.all.ref(s.NodeID)[0], Network: s.Network, Subnet: s.Subnet.String(), Ports: s.Ports, Dns: s.Dns, SetAt: s.SetAt, SetBy: s.SetBy, UploadLimit: uploadLimit(s, now),
		State: nil, Services: s.Services, Check: s.CheckAt, Problem: s.Problem, ReportedAt: s.ReportedAt, Uses: []apigen.ShareUse{}, Conflicts: f.all.overlapping(s, shares)}
	if s.State != nil {
		state, err := apigen.ParseShareState(*s.State)
		if err != nil {
			return out, err
		}
		out.State = &state
	}
	for _, u := range uses {
		if u.SharerID != s.NodeID {
			continue
		}
		v := apigen.ShareUse{Node: f.all.ref(u.NodeID)[0], Setting: apigen.ShareUseSetting{}, Trial: u.ID, Seconds: u.Seconds, RequestedAt: u.RequestedAt, RequestedBy: u.RequestedBy,
			State: nil, Problem: u.SaidProblem, StateSince: u.SaidAt}
		if v.Setting, err = apigen.ParseShareUseSetting(u.State); err != nil {
			return out, err
		}
		if u.SaidState != nil {
			state, err := apigen.ParseShareUseState(*u.SaidState)
			if err != nil {
				return out, err
			}
			v.State = &state
		}
		out.Uses = append(out.Uses, v)
	}
	slices.SortFunc(out.Uses, func(a, b apigen.ShareUse) int { return byTarget(a.Node, b.Node) })
	return out, nil
}

// Shares are all shared networks, with who uses them.
func (n *Nodes) Shares(ctx context.Context) (apigen.ShareList, error) {
	out := apigen.ShareList{Shares: []apigen.Share{}}
	err := n.read(ctx, func(q *store.Queries) error {
		f, err := n.readSubnets(ctx, q)
		if err != nil {
			return err
		}
		shares, uses, err := readShares(ctx, q)
		if err != nil {
			return err
		}
		for _, s := range shares {
			v, err := f.viewShare(s, n.now(), shares, uses)
			if err != nil {
				return err
			}
			out.Shares = append(out.Shares, v)
		}
		slices.SortFunc(out.Shares, func(a, b apigen.Share) int { return byTarget(a.Node, b.Node) })
		return nil
	})
	return out, err
}

// changeShare is a write about what a node shares, which ends with that as it is then. It has both locks, as changeSubnets has.
func (n *Nodes) changeShare(ctx context.Context, sharer string, do func(*tx, store.Node, *subnetFacts, []store.NodeShare, []store.ShareUse) error) (out apigen.Share, err error) {
	err = n.write(ctx, func(t *tx) error {
		if err := t.lockWorkload(ctx); err != nil {
			return err
		}
		node, err := find(ctx, t.Queries, sharer)
		if err != nil {
			return err
		}
		f, err := n.readSubnets(ctx, t.Queries)
		if err != nil {
			return err
		}
		shares, uses, err := readShares(ctx, t.Queries)
		if err != nil {
			return err
		}
		if err := do(t, node, f, shares, uses); err != nil {
			return err
		}
		if shares, uses, err = readShares(ctx, t.Queries); err != nil {
			return err
		}
		if s := shareOf(shares, node.ID); s != nil {
			out, err = f.viewShare(*s, n.now(), shares, uses)
		}
		return err
	})
	return out, err
}

// uploadLimit is the one in force; nil is none.
func uploadLimit(s store.NodeShare, now time.Time) *apigen.UploadLimit {
	if s.UploadMbit == nil || s.UploadUntil != nil && !now.Before(*s.UploadUntil) {
		return nil
	}
	return &apigen.UploadLimit{Mbit: *s.UploadMbit, Until: s.UploadUntil}
}

// isUsed reports whether a node uses the share, or the devices that come in at its node do.
func isUsed(ctx context.Context, q *store.Queries, uses []store.ShareUse, sharer string) (bool, error) {
	if slices.ContainsFunc(uses, func(u store.ShareUse) bool { return u.SharerID == sharer }) {
		return true, nil
	}
	return isEntrance(ctx, q, sharer)
}

// takesAway reports whether something that a user of the share reaches now would be gone.
func takesAway(before store.NodeShare, after store.PutShareParams) bool {
	return before.Network != after.Network || before.Subnet != after.Subnet || before.Dns != nil && after.Dns == nil ||
		slices.ContainsFunc(before.Ports, func(port int32) bool { return !slices.Contains(after.Ports, port) })
}

// PutShare shares one network of a node. No other node uses it before UseShare.
func (n *Nodes) PutShare(ctx context.Context, target string, r apigen.ShareRequest, by string) (none apigen.Share, _ error) {
	row, err := wantedShare(r)
	if err != nil {
		return none, err
	}
	return n.changeShare(ctx, target, func(t *tx, node store.Node, f *subnetFacts, shares []store.NodeShare, uses []store.ShareUse) error {
		row.NodeID, row.SetAt, row.SetBy = node.ID, n.now(), by
		before := shareOf(shares, node.ID)
		used, err := isUsed(ctx, t.Queries, uses, node.ID)
		if err != nil {
			return err
		}
		if before != nil && takesAway(*before, row) && used {
			return ErrShareInUse
		}
		if before != nil && (before.Network != row.Network || before.Subnet != row.Subnet) {
			before = nil
		}
		// Whatever some agent reports since, the ports and the DNS of a network that is shared can be corrected. The list shows the conflict.
		if before == nil {
			if err := f.mayShare(node, row); err != nil {
				return err
			}
			if conflicts := f.all.overlapping(store.NodeShare{NodeID: node.ID, Network: row.Network, Subnet: row.Subnet}, shares); len(conflicts) > 0 {
				return conflictRefusal(conflicts)
			}
		}
		if before != nil && before.CheckAt != nil && isCheck(*before.CheckAt, row.Subnet, row.Ports) {
			row.CheckAt = before.CheckAt
		}
		if before == nil {
			if err := t.DeleteShare(ctx, node.ID); err != nil { // with what the agent said of another one
				return err
			}
		}
		n.Log.InfoContext(ctx, "a node shares a network", "node", node.ID, "target", node.TargetName, "network", row.Network, "subnet", row.Subnet, "ports", row.Ports,
			"dns", orNone(row.Dns), "by", by)
		if err := t.PutShare(ctx, row); err != nil {
			return err
		}
		return n.shareChanged(ctx, t, node.ID)
	})
}

// mayShare refuses a network that is not there as the admin says.
func (f *subnetFacts) mayShare(node store.Node, row store.PutShareParams) error {
	if f.swarms[node.ID].Role != apigen.SwarmRoleManager {
		return refusal("no-manager", "%s manages no swarm, as far as is known here", node.TargetName)
	}
	for _, m := range f.all.nodes {
		if m.ref.ID != node.ID {
			continue
		}
		for _, network := range m.networks {
			if network.Name == row.Network && network.Scope == swarmScope && slices.Contains(network.Subnets, row.Subnet.String()) {
				return nil
			}
		}
	}
	return refusal("no-such-network", "%s reports no network %s of its swarm with the subnet %s", node.TargetName, row.Network, row.Subnet)
}

// shareChanged brings a share to both processes of its node, and to the other nodes.
func (n *Nodes) shareChanged(ctx context.Context, t *tx, node string) error {
	t.workload = true
	if _, err := (&work{Queries: t.Queries}).change(ctx, node); err != nil {
		return err
	}
	if err := t.touch(ctx, node); err != nil {
		return err
	}
	return t.tell(ctx, changeSettings, node)
}

// DeleteShare ends a share that nobody uses.
func (n *Nodes) DeleteShare(ctx context.Context, target, by string) error {
	_, err := n.changeShare(ctx, target, func(t *tx, node store.Node, _ *subnetFacts, shares []store.NodeShare, uses []store.ShareUse) error {
		if shareOf(shares, node.ID) == nil {
			return ErrNoShare
		}
		if used, err := isUsed(ctx, t.Queries, uses, node.ID); err != nil {
			return err
		} else if used {
			return ErrShareInUse
		}
		n.Log.InfoContext(ctx, "a node shares its network no longer", "node", node.ID, "target", node.TargetName, "by", by)
		if err := t.DeleteShare(ctx, node.ID); err != nil {
			return err
		}
		return n.shareChanged(ctx, t, node.ID)
	})
	return err
}

// LimitUploads sets what the nodes behind one internet address may send together into the network that a node shares (nodes-47).
func (n *Nodes) LimitUploads(ctx context.Context, target string, r apigen.UploadLimitRequest, by string) (none apigen.Share, _ error) {
	switch {
	case r.Mbit != 0 && (r.Mbit < minUploadMbit || r.Mbit > maxUploadMbit):
		return none, Invalid("mbit is %d, not between %d and %d, nor 0 for no limit", r.Mbit, minUploadMbit, maxUploadMbit)
	case r.Seconds != nil && (*r.Seconds < 1 || *r.Seconds > maxUploadSeconds):
		return none, Invalid("seconds is %d, not between 1 and %d", *r.Seconds, maxUploadSeconds)
	}
	return n.changeShare(ctx, target, func(t *tx, node store.Node, _ *subnetFacts, shares []store.NodeShare, _ []store.ShareUse) error {
		if shareOf(shares, node.ID) == nil {
			return ErrNoShare
		}
		row := store.SetUploadLimitParams{NodeID: node.ID}
		if r.Mbit != 0 {
			row.UploadMbit = &r.Mbit
			if r.Seconds != nil {
				until := n.now().Add(time.Duration(*r.Seconds) * time.Second)
				row.UploadUntil = &until
			}
		}
		n.Log.InfoContext(ctx, "the upload limit of a shared network is set", "node", node.ID, "target", node.TargetName, "mbit", r.Mbit, "until", row.UploadUntil, "by", by)
		if err := t.SetUploadLimit(ctx, row); err != nil {
			return err
		}
		if _, err := t.change(ctx); err != nil { // the node's own part of its list
			return err
		}
		return t.tell(ctx, changeSettings, node.ID)
	})
}

// UseShare says whether a node uses a shared network: that of another one, or its own. The machine that shares is itself outside of its
// swarm's network, as all others are.
func (n *Nodes) UseShare(ctx context.Context, target, sharer string, r apigen.ShareUseRequest, by string) (none apigen.Share, _ error) {
	seconds := int32(defaultTrial)
	if r.Seconds != nil {
		seconds = *r.Seconds
	}
	switch {
	case r.State.IsZero():
		return none, errNoSetting
	case seconds < minTrial || seconds > maxTrial:
		return none, Invalid("seconds is %d, not between %d and %d", seconds, minTrial, maxTrial)
	case r.ID != "" && r.State != apigen.ShareUseSettingOn:
		return none, Invalid("id is that of the trial that has passed, and goes with on only")
	}
	return n.changeShare(ctx, sharer, func(t *tx, from store.Node, f *subnetFacts, shares []store.NodeShare, uses []store.ShareUse) error {
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		share := shareOf(shares, from.ID)
		if share == nil {
			return ErrNoShare
		}
		var use *store.ShareUse
		for i := range uses {
			if uses[i].NodeID == node.ID && uses[i].SharerID == from.ID {
				use = &uses[i]
			}
		}
		switch r.State {
		case apigen.ShareUseSettingOff:
			if use == nil {
				return nil
			}
			_, err = t.DeleteShareUse(ctx, store.DeleteShareUseParams{NodeID: node.ID, SharerID: from.ID})
		case apigen.ShareUseSettingTrial:
			err = n.tryShare(ctx, t, node, from, f, *share, shares, use, seconds, by)
		default:
			if use == nil || r.ID != "" && r.ID != use.ID {
				return ErrNoTrial
			}
			if use.State == apigen.ShareUseSettingOn.String() && !notUsed(use.SaidState) {
				return nil
			}
			if !confirmable(*use, n.now()) {
				return ErrNoTrial
			}
			err = t.ConfirmTrial(ctx, store.ConfirmTrialParams{NodeID: node.ID, SharerID: from.ID, RequestedAt: n.now(), RequestedBy: by})
		}
		if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the use of a shared network is set", "node", node.ID, "target", node.TargetName, "sharer", from.TargetName, "subnet", share.Subnet, "state", r.State, "by", by)
		if _, err := t.change(ctx); err != nil { // the node's own part of its list
			return err
		}
		return t.tell(ctx, changeSettings, node.ID, from.ID)
	})
}

func (n *Nodes) tryShare(ctx context.Context, t *tx, node, from store.Node, f *subnetFacts, share store.NodeShare, shares []store.NodeShare, use *store.ShareUse, seconds int32, by string) error {
	for _, one := range []store.Node{node, from} {
		if one.Address == nil {
			return refusal("not-joined", "%s has not joined the network", one.TargetName)
		}
	}
	if use != nil && use.State == apigen.ShareUseSettingOn.String() && !notUsed(use.SaidState) {
		return ErrAlreadyOn
	}
	own := slices.DeleteFunc(f.all.overlapping(share, shares), func(c apigen.SubnetConflict) bool { return c.Second.Nodes[0].ID != node.ID })
	if len(own) > 0 {
		return conflictRefusal(own)
	}
	id, err := n.newID()
	if err != nil {
		return err
	}
	return t.PutTrial(ctx, store.PutTrialParams{NodeID: node.ID, SharerID: from.ID, ID: id, Seconds: seconds, RequestedAt: n.now(), RequestedBy: by})
}

// notUsed reports whether the agent has no route any more, whatever is set: its time was over when on came, somebody at the machine
// ended it, or another machine has joined in its place and has said nothing yet. Only another trial brings it back.
func notUsed(said *string) bool {
	switch deref(said) {
	case "", apigen.ShareUseStateFailed.String(), apigen.ShareUseStateExpired.String(), apigen.ShareUseStateStopped.String():
		return true
	}
	return false
}

// confirmable reports whether on may follow: the agent said of this very trial that it passed, and still runs it. The agent began it
// later than it was requested, so its time ends later than here.
func confirmable(u store.ShareUse, now time.Time) bool {
	return deref(u.SaidState) == apigen.ShareUseStatePassed.String() && now.Before(u.RequestedAt.Add(time.Duration(u.Seconds)*time.Second))
}

// addShares puts the shared networks into the peer list of a node. Without any the list is what it was before there were shares.
func addShares(ctx context.Context, q *store.Queries, out *apigen.PeerList, now time.Time) error {
	shares, uses, err := readShares(ctx, q)
	if err != nil {
		return err
	}
	if s := shareOf(shares, out.Self.ID); s != nil {
		out.Self.Shares = []apigen.OwnShare{{Network: s.Network, Subnet: s.Subnet.String(), Ports: s.Ports, Dns: s.Dns, Users: []string{}, UploadLimit: uploadLimit(*s, now)}}
	}
	for i := range out.Peers {
		if s := shareOf(shares, out.Peers[i].ID); s != nil {
			out.Peers[i].Shares = []apigen.PeerShare{{Subnet: s.Subnet.String(), Check: s.CheckAt}}
		}
	}
	for _, u := range uses {
		own := u.SharerID == out.Self.ID
		if u.NodeID != out.Self.ID && !own {
			continue
		}
		state, err := apigen.ParseShareUseSetting(u.State)
		if err != nil {
			return err
		}
		if state == apigen.ShareUseSettingTrial && now.After(u.RequestedAt.Add(time.Duration(u.Seconds)*time.Second+trialGrace)) {
			continue
		}
		if address := addressOf(out, u.NodeID); own && address != "" {
			out.Self.Shares[0].Users = append(out.Self.Shares[0].Users, address)
		}
		if u.NodeID != out.Self.ID {
			continue
		}
		out.Self.Uses = append(out.Self.Uses, apigen.WantedUse{Subnet: shareOf(shares, u.SharerID).Subnet.String(), State: state, ID: u.ID, Seconds: u.Seconds})
	}
	slices.SortFunc(out.Self.Uses, func(a, b apigen.WantedUse) int { return cmp.Compare(a.Subnet, b.Subnet) })
	for _, s := range out.Self.Shares {
		slices.Sort(s.Users)
	}
	return nil
}

// addressOf is that of a node in a peer list, "" of one that has not joined.
func addressOf(l *apigen.PeerList, node string) string {
	if node == l.Self.ID {
		return l.Self.Address
	}
	for _, p := range l.Peers {
		if p.ID == node {
			return p.Address
		}
	}
	return ""
}

func wantedShares(s store.NodeShare) []apigen.WantedShare {
	return []apigen.WantedShare{{Network: s.Network, Subnet: s.Subnet.String(), Ports: s.Ports, Dns: s.Dns}}
}

// isCheck reports whether an address of an agent is one of its share, on a port that the others may call. Else a node could have
// the others call anything.
func isCheck(raw string, subnet netip.Prefix, ports []int32) bool {
	at, err := netip.ParseAddrPort(raw)
	return err == nil && at.String() == raw && subnet.Contains(at.Addr()) && slices.Contains(ports, int32(at.Port()))
}

const (
	maxReportedShares = 16
	maxReportedUses   = 253
)

// cleanShares checks what a report says of the shares.
func cleanShares(r *apigen.AgentReport) error {
	if len(r.Shares) > maxReportedShares || len(r.Uses) > maxReportedUses {
		return Invalid("more than %d shares or %d uses", maxReportedShares, maxReportedUses)
	}
	for i := range r.Shares {
		s := &r.Shares[i]
		if s.State.IsZero() || s.Services < 0 {
			return Invalid("a share has no state, or a negative number of services")
		}
		s.Problem = oneLine(s.Problem, maxProblem)
	}
	for i := range r.Uses {
		u := &r.Uses[i]
		if u.State.IsZero() {
			return Invalid("a use has no state")
		}
		u.Problem = oneLine(u.Problem, maxProblem)
	}
	return nil
}

// takeShares takes over what the agent of a node says of its share and of its uses. It never makes or changes one.
func (n *Nodes) takeShares(ctx context.Context, t *tx, node string, r apigen.AgentReport) error {
	shares, uses, err := readShares(ctx, t.Queries)
	if err != nil {
		return err
	}
	news := false
	if s := shareOf(shares, node); s != nil {
		for _, said := range r.Shares {
			if said.Subnet != s.Subnet.String() {
				continue
			}
			check := s.CheckAt
			if said.Check != nil && isCheck(*said.Check, s.Subnet, s.Ports) {
				check = said.Check
			}
			state := said.State.String()
			if !same(check, s.CheckAt) { // the users get it with their list
				if err := t.touch(ctx, node); err != nil {
					return err
				}
				news = true
			}
			news = news || deref(s.State) != state || s.Services == nil || *s.Services != said.Services || !same(s.Problem, said.Problem)
			now := n.now()
			if err := t.SetShareReport(ctx, store.SetShareReportParams{NodeID: node, State: &state, Services: &said.Services, CheckAt: check, Problem: said.Problem, ReportedAt: &now}); err != nil {
				return err
			}
			break
		}
	}
	for _, u := range uses {
		if u.NodeID != node {
			continue
		}
		subnet := shareOf(shares, u.SharerID).Subnet.String()
		for _, said := range r.Uses {
			state := said.State.String()
			if said.Subnet != subnet || said.ID != u.ID || deref(u.SaidState) == state && same(u.SaidProblem, said.Problem) {
				continue
			}
			since := n.now()
			if deref(u.SaidState) == state {
				since = *u.SaidAt
			}
			if err := t.SetShareUseReport(ctx, store.SetShareUseReportParams{NodeID: node, SharerID: u.SharerID, SaidState: &state, SaidProblem: said.Problem, SaidAt: &since}); err != nil {
				return err
			}
			news = true
			break
		}
	}
	if !news {
		return nil
	}
	return t.tell(ctx, changeReport, node)
}

// forgetShares drops what a machine from before said, and the trials of others with it: they say nothing about the machine that comes. What
// is on, or shared, stays.
func (t *tx) forgetShares(ctx context.Context, node string) error {
	if err := t.ForgetShareReport(ctx, node); err != nil {
		return err
	}
	if err := t.DeleteTrialsWith(ctx, node); err != nil {
		return err
	}
	return t.ForgetShareUseReports(ctx, node)
}
