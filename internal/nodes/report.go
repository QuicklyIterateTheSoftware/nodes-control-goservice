package nodes

import (
	"cmp"
	"context"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxReportedAddresses = 32
	maxPaths             = 253
	maxTests             = 2048
	maxInterface         = 64
	maxProblem           = 200
)

// agentVersion is a version of the platform, year.monthday.time, or what a developer's build says.
var agentVersion = regexp.MustCompile(`^(2[0-9]{3}\.[1-9][0-9]{2,3}\.(0|[1-9][0-9]{0,5})|dev)$`)

// agentImage is what a release of this repository, and so of the agent, publishes (.config/qits/release.yml).
const agentImage = "qits/nodes-control"

// machineAddress reads an address at which another machine may reach one, in any network but this one.
func (n *Nodes) machineAddress(raw string) (netip.Addr, error) {
	a, err := netip.ParseAddr(raw)
	if err != nil || a.Zone() != "" || a.Is4In6() {
		return a, Invalid("%.80q is no address", raw)
	}
	if !a.IsGlobalUnicast() || n.Network.CIDR.Contains(a) {
		return a, Invalid("%s is no address at which another machine reaches this one", a)
	}
	return a, nil
}

// printable reports whether s is one line of 1 to most characters.
func printable(s string, most int) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= most &&
		!slices.ContainsFunc([]rune(s), func(r rune) bool { return !unicode.IsPrint(r) })
}

func (n *Nodes) reportedAddresses(node string, in []apigen.ReportedAddress) ([]store.InsertReportedAddressParams, error) {
	if len(in) > maxReportedAddresses {
		return nil, Invalid("%d addresses, more than %d", len(in), maxReportedAddresses)
	}
	var out []store.InsertReportedAddressParams
	for _, a := range in {
		address, err := n.machineAddress(a.Address)
		if err != nil {
			return nil, err
		}
		if a.Kind.IsZero() {
			return nil, Invalid("a kind is missing: lan, public or other")
		}
		if a.Kind == apigen.AddressKindPublic {
			if _, err := publicAddress(a.Address); err != nil {
				return nil, err
			}
		}
		if !printable(a.Interface, maxInterface) {
			return nil, Invalid("the interface of %s is not 1 to %d printable characters", address, maxInterface)
		}
		if slices.ContainsFunc(out, func(r store.InsertReportedAddressParams) bool { return r.Address == address }) {
			return nil, Invalid("%s is listed twice", address)
		}
		out = append(out, store.InsertReportedAddressParams{NodeID: node, Address: address, Interface: a.Interface, Kind: a.Kind.String()})
	}
	return out, nil
}

// sane reports whether a time from outside can be real. One whose year does not have four digits in UTC cannot
// even be written as JSON, and would end every answer that has it.
func sane(t time.Time) bool { return t.UTC().Year() >= 2000 && t.UTC().Year() <= 2100 }

func reportedPaths(node string, in []apigen.ReportedPath) ([]store.InsertPathParams, error) {
	if len(in) > maxPaths {
		return nil, Invalid("%d paths, more than %d", len(in), maxPaths)
	}
	var out []store.InsertPathParams
	for _, p := range in {
		row := store.InsertPathParams{NodeID: node, PeerID: p.Peer, Way: p.Way.String(), Since: p.Since}
		switch {
		case p.Way.IsZero():
			return nil, Invalid("a way is missing: direct, gateway or none")
		case !sane(p.Since):
			return nil, Invalid("since is missing, or its year is not 2000 to 2100")
		case (p.Way == apigen.PathWayGateway) != (p.Gateway != ""):
			return nil, Invalid("a path names its gateway when its way is gateway, and only then")
		case p.Problem != "" && !printable(p.Problem, maxProblem):
			return nil, Invalid("a problem is one line of at most %d characters", maxProblem)
		case slices.ContainsFunc(out, func(r store.InsertPathParams) bool { return r.PeerID == p.Peer }):
			return nil, Invalid("%.80q is listed twice", p.Peer)
		}
		if p.Gateway != "" {
			row.GatewayID = &p.Gateway
		}
		if p.Problem != "" {
			row.Problem = &p.Problem
		}
		if p.SeenAt != "" {
			seen, err := netip.ParseAddr(p.SeenAt)
			if err != nil || seen.Zone() != "" || seen.Is4In6() {
				return nil, Invalid("%.80q is no address", p.SeenAt)
			}
			row.SeenAt = &seen
		}
		out = append(out, row)
	}
	return out, nil
}

func reportedTests(now time.Time, in []apigen.ReportedTest) ([]store.Test, error) {
	if len(in) > maxTests {
		return nil, Invalid("%d tests, more than %d", len(in), maxTests)
	}
	type at struct {
		peer    string
		address netip.Addr
	}
	seen := map[at]bool{}
	var out []store.Test
	for _, r := range in {
		address, err := netip.ParseAddr(r.Address)
		if err != nil || address.Zone() != "" || address.Is4In6() {
			return nil, Invalid("%.80q is no address", r.Address)
		}
		if err := validPort(r.Port); err != nil {
			return nil, err
		}
		switch {
		case r.RoundTripMicros != nil && *r.RoundTripMicros < 1:
			return nil, Invalid("roundTripMicros is %d; it is left out when no answer came", *r.RoundTripMicros)
		case !sane(r.TestedAt):
			return nil, Invalid("testedAt is missing, or its year is not 2000 to 2100")
		case r.TestedAt.After(now.Add(clockSkew)):
			return nil, Invalid("testedAt is in the future: %s", r.TestedAt.UTC().Format(time.RFC3339))
		case seen[at{r.Peer, address}]:
			return nil, Invalid("the test of %.80q at %s is listed twice", r.Peer, address)
		}
		seen[at{r.Peer, address}] = true
		out = append(out, store.Test{PeerID: r.Peer, Address: address, Port: r.Port, RoundTripMicros: r.RoundTripMicros, TestedAt: r.TestedAt})
	}
	return out, nil
}

// Report replaces what an agent said of its machine. A path to or through a node that has left meanwhile
// is left out.
func (n *Nodes) Report(ctx context.Context, agent Agent, report apigen.AgentReport) error {
	if !agentVersion.MatchString(report.AgentVersion) {
		return Invalid("agentVersion is %.20q, and neither a release such as 2026.1224.93000 nor dev", report.AgentVersion)
	}
	if err := validPort(report.Port); err != nil {
		return err
	}
	addresses, err := n.reportedAddresses(agent.id, report.Addresses)
	if err != nil {
		return err
	}
	paths, err := reportedPaths(agent.id, report.Paths)
	if err != nil {
		return err
	}
	tests, err := reportedTests(n.now(), report.Tests)
	if err != nil {
		return err
	}
	if err := cleanShares(&report); err != nil {
		return err
	}
	if err := validSeen(n.now(), report.Devices); err != nil {
		return err
	}
	if err := n.contact(ctx, agent); err != nil {
		return err
	}
	return n.write(ctx, func(t *tx) error {
		t.reported = true
		nodes, err := t.ListNodes(ctx)
		if err != nil {
			return err
		}
		joined := map[string]store.Node{}
		for _, node := range nodes {
			if node.Address != nil {
				joined[node.ID] = node
			}
		}
		self, ok := joined[agent.id]
		if !ok || keysOf(self) != agent.keys {
			return ErrAgentRefused // since the token was checked
		}
		if err := t.tellReport(ctx, self, report, addresses); err != nil {
			return err
		}
		if err := t.SetReport(ctx, store.SetReportParams{ID: agent.id, At: n.now(), Version: report.AgentVersion, Port: report.Port, Wsl2Nat: report.Wsl2Nat, ProxyProblem: proxyProblem(report)}); err != nil {
			return err
		}
		if err := t.DeleteReportedAddresses(ctx, agent.id); err != nil {
			return err
		}
		for _, row := range addresses {
			if err := t.InsertReportedAddress(ctx, row); err != nil {
				return err
			}
		}
		before, err := t.ListPaths(ctx, agent.id)
		if err != nil {
			return err
		}
		if err := t.DeletePaths(ctx, agent.id); err != nil {
			return err
		}
		for _, row := range paths {
			_, known := joined[row.PeerID]
			if row.GatewayID != nil && known {
				_, known = joined[*row.GatewayID]
			}
			if !known || row.PeerID == agent.id {
				continue
			}
			if err := t.InsertPath(ctx, row); err != nil {
				return err
			}
		}
		after, err := t.ListPaths(ctx, agent.id)
		if err != nil {
			return err
		}
		if !samePaths(before, after) {
			if err := t.tell(ctx, changePaths, agent.id); err != nil {
				return err
			}
		}
		if err := t.DeleteTests(ctx, agent.id); err != nil {
			return err
		}
		if err := t.putTests(ctx, agent.id, tests); err != nil {
			return err
		}
		if err := n.takeShares(ctx, t, agent.id, report); err != nil {
			return err
		}
		if err := t.seeDevices(ctx, agent.id, report.Devices); err != nil {
			return err
		}
		if self.ListenPort != nil && *self.ListenPort == report.Port {
			return nil
		}
		return n.portChanged(ctx, t, agent.id)
	})
}

// proxyProblem is what the table keeps of the proxy: nil without one, and empty while it serves.
func proxyProblem(report apigen.AgentReport) *string {
	if report.Proxy == nil {
		return nil
	}
	problem := deref(oneLine(report.Proxy.Problem, maxProblem))
	return &problem
}

// tellReport tells of a report that says something new, beside the paths: most repeat the last one.
func (t *tx) tellReport(ctx context.Context, before store.Node, report apigen.AgentReport, addresses []store.InsertReportedAddressParams) error {
	all, err := t.ListReportedAddresses(ctx)
	if err != nil {
		return err
	}
	was, is := map[store.ReportedAddress]bool{}, map[store.ReportedAddress]bool{}
	for _, a := range all {
		if a.NodeID == before.ID {
			was[a] = true
		}
	}
	for _, a := range addresses {
		is[store.ReportedAddress(a)] = true
	}
	if before.ReportedAt != nil && *before.AgentVersion == report.AgentVersion && *before.ListenPort == report.Port &&
		before.Wsl2Nat == report.Wsl2Nat && same(before.ProxyProblem, proxyProblem(report)) && maps.Equal(was, is) {
		return nil
	}
	return t.tell(ctx, changeReport, before.ID)
}

// samePaths reports whether two reports of a node show the same ways. Since when does not count: it is new
// after each restart of the agent.
func samePaths(a, b []store.Path) bool {
	type way struct {
		peer, way, gateway, problem string
		seen                        netip.Addr
	}
	ways := func(paths []store.Path) map[way]bool {
		out := map[way]bool{}
		for _, p := range paths {
			w := way{p.PeerID, p.Way, deref(p.GatewayID), deref(p.Problem), netip.Addr{}}
			if p.SeenAt != nil {
				w.seen = *p.SeenAt
			}
			out[w] = true
		}
		return out
	}
	return maps.Equal(ways(a), ways(b))
}

// AgentPins are the versions of the agent in use, each with the nodes whose agent last reported it.
func (n *Nodes) AgentPins(ctx context.Context) (apigen.AgentPins, error) {
	out := apigen.AgentPins{GeneratedAt: n.now(), Pins: []apigen.AgentPin{}}
	rows, err := store.New(n.Pool).ListAgentVersions(ctx)
	for _, r := range rows {
		if last := len(out.Pins) - 1; last < 0 || out.Pins[last].Version != r.Version {
			out.Pins = append(out.Pins, apigen.AgentPin{Image: agentImage, Version: r.Version, Targets: nil})
		}
		pin := &out.Pins[len(out.Pins)-1]
		pin.Targets = append(pin.Targets, apigen.AgentPinTarget{Name: r.TargetName, Reason: apigen.AgentPinReasonRunning})
	}
	return out, err
}

// putTests stores the results of a node's agent, in one statement: those of tests that it is asked for.
func (t *tx) putTests(ctx context.Context, node string, tests []store.Test) error {
	s, err := readSituation(ctx, t.Queries)
	if err != nil {
		return err
	}
	asks := s.asksOf(node)
	rows := store.InsertTestsParams{NodeID: node}
	for _, r := range tests {
		if !asks[r.PeerID].wants(r) {
			continue
		}
		rows.Peers, rows.Addresses, rows.Ports = append(rows.Peers, r.PeerID), append(rows.Addresses, r.Address), append(rows.Ports, r.Port)
		rows.TestedAt = append(rows.TestedAt, r.TestedAt)
		micros := int32(0)
		if r.RoundTripMicros != nil {
			micros = *r.RoundTripMicros
		}
		rows.RoundTrips = append(rows.RoundTrips, micros)
	}
	if rows.Peers == nil {
		return nil
	}
	return t.InsertTests(ctx, rows)
}

// portChanged tells both ends of each direct connection that dials the port this node reports.
func (n *Nodes) portChanged(ctx context.Context, t *tx, node string) error {
	directs, err := t.ListDirectConnections(ctx)
	if err != nil {
		return err
	}
	for _, d := range directs {
		if d.CalleeID == node && d.Port == nil {
			if err := t.touch(ctx, d.CallerID, d.CalleeID); err != nil {
				return err
			}
		}
	}
	return nil
}

// touch gives nodes the revision of this write: their entries in the peer lists change.
func (t *tx) touch(ctx context.Context, nodes ...string) error {
	revision, err := t.change(ctx)
	if err != nil {
		return err
	}
	for _, id := range nodes {
		if err := t.SetNodeRevision(ctx, store.SetNodeRevisionParams{ID: id, Revision: revision}); err != nil {
			return err
		}
	}
	return nil
}

// forget drops what the agent of a node reported, and what others reported of it and of their ways through
// it: another machine has its keys now, or none.
func (t *tx) forget(ctx context.Context, node string) error {
	if err := t.DeleteReportedAddresses(ctx, node); err != nil {
		return err
	}
	if err := t.DeleteAgentUpdate(ctx, node); err != nil {
		return err
	}
	if err := t.DeleteUpdaterQuestion(ctx, node); err != nil {
		return err
	}
	if err := t.ClearAgentUpdateWait(ctx, node); err != nil {
		return err
	}
	if err := t.ClearAgentUpdateBehind(ctx, node); err != nil {
		return err
	}
	if err := t.DeleteTestsWith(ctx, node); err != nil {
		return err
	}
	if err := t.forgetShares(ctx, node); err != nil {
		return err
	}
	return t.DeletePathsWith(ctx, node)
}

// Paths are the ways of a node to its peers, as its agent last reported them.
func (n *Nodes) Paths(ctx context.Context, target string) ([]apigen.NodePath, error) {
	out := []apigen.NodePath{}
	err := n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		refs, err := references(ctx, q)
		if err != nil {
			return err
		}
		paths, err := q.ListPaths(ctx, node.ID)
		if err != nil {
			return err
		}
		for _, p := range paths {
			way, err := apigen.ParsePathWay(p.Way)
			if err != nil {
				return err
			}
			v := apigen.NodePath{Peer: refs[p.PeerID], Way: way, Gateway: nil, Since: p.Since, Problem: p.Problem, SeenAt: nil}
			if p.SeenAt != nil {
				seen := p.SeenAt.String()
				v.SeenAt = &seen
			}
			if p.GatewayID != nil {
				gateway := refs[*p.GatewayID]
				v.Gateway = &gateway
			}
			out = append(out, v)
		}
		return nil
	})
	slices.SortFunc(out, func(a, b apigen.NodePath) int {
		return cmp.Or(cmp.Compare(a.Peer.Target, b.Peer.Target), cmp.Compare(a.Peer.ID, b.Peer.ID))
	})
	return out, err
}

// references are the nodes by id, for what names them.
func references(ctx context.Context, q *store.Queries) (map[string]apigen.NodeRef, error) {
	nodes, err := q.ListNodes(ctx)
	out := map[string]apigen.NodeRef{}
	for _, node := range nodes {
		out[node.ID] = apigen.NodeRef{ID: node.ID, Target: node.TargetName}
	}
	return out, err
}
