package nodes

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The refusals of suggestions.
var (
	ErrUnknownSuggestion = refusal("unknown-suggestion", "no such suggestion: its test may have failed since")
	ErrNotOpen           = refusal("suggestion-not-open", "the suggestion was accepted or dismissed before")
)

// call is one direction between two nodes.
type call struct{ caller, callee string }

// pair is the same for both directions.
func (c call) pair() call { return call{min(c.caller, c.callee), max(c.caller, c.callee)} }

// ask is where a caller is to test whether a callee answers.
type ask struct {
	addresses []netip.Addr
	port      int32
}

func (a ask) equal(b ask) bool { return a.port == b.port && slices.Equal(a.addresses, b.addresses) }

// wants reports whether this is a result of the test.
func (a ask) wants(r store.Test) bool {
	return a.port == r.Port && slices.Contains(a.addresses, r.Address)
}

// situation is what decides which nodes test each other.
type situation struct {
	nodes       []store.Node          // that have joined and reported
	public      []store.PublicAddress // where gateways can be dialled
	gateways    map[string]bool
	places      map[string][]netip.Prefix // where gateways are
	seen        map[string][]sighting     // where nodes are, as gateways say, in the order of the gateways
	reported    map[string][]store.ReportedAddress
	connected   map[call]bool // by pair
	settled     map[call][]netip.Addr
	suggestions []store.Suggestion
}

func readSituation(ctx context.Context, q *store.Queries) (situation, error) {
	s := situation{gateways: map[string]bool{}, places: map[string][]netip.Prefix{}, seen: map[string][]sighting{}, reported: map[string][]store.ReportedAddress{},
		connected: map[call]bool{}, settled: map[call][]netip.Addr{}}
	nodes, err := q.ListNodes(ctx)
	if err != nil {
		return s, err
	}
	for _, node := range nodes {
		if !isPublicEndpoint(node) && node.Address != nil && node.ListenPort != nil {
			s.nodes = append(s.nodes, node)
		}
	}
	recorded, err := q.ListPublicAddresses(ctx)
	if err != nil {
		return s, err
	}
	reported, err := q.ListReportedAddresses(ctx)
	if err != nil {
		return s, err
	}
	s.public = withDetected(recorded, nodes, reported)
	for _, a := range s.public {
		s.gateways[a.NodeID] = true
		s.places[a.NodeID] = append(s.places[a.NodeID], site(a.Address))
	}
	seen, err := q.ListSeen(ctx)
	if err != nil {
		return s, err
	}
	seen = slices.DeleteFunc(seen, func(a store.ListSeenRow) bool { return !s.gateways[a.NodeID] }) // only gateways are believed
	crowd := map[sighting]int{}
	for _, a := range seen {
		crowd[sighting{a.NodeID, site(a.SeenAt)}]++
	}
	for _, a := range seen {
		at := sighting{a.NodeID, site(a.SeenAt)}
		// A private address is a translation on the gateway's own machine, which all nodes have.
		if isPublic(a.SeenAt) && crowd[at] <= maxAtOnePlace {
			s.seen[a.PeerID] = append(s.seen[a.PeerID], at)
		}
	}
	for _, a := range reported {
		s.reported[a.NodeID] = append(s.reported[a.NodeID], a)
	}
	directs, err := q.ListDirectConnections(ctx)
	if err != nil {
		return s, err
	}
	for _, d := range directs {
		s.connected[call{d.CallerID, d.CalleeID}.pair()] = true
	}
	s.suggestions, err = q.ListSuggestions(ctx)
	for _, g := range s.suggestions {
		pair := call{g.CallerID, g.CalleeID}.pair()
		s.settled[pair] = append(s.settled[pair], g.Settled...)
	}
	return s, err
}

// What a node says decides where others send packets, so there are bounds to it.
const (
	maxTested     = 4  // addresses of one node, of the public ones and of the others each
	maxAtOnePlace = 32 // nodes; a gateway that sees more at one address is wrong, or they are strangers
)

// sighting is where a gateway sees a node.
type sighting struct {
	gateway string
	place   netip.Prefix
}

// together reports whether two nodes are behind the same router. A gateway has to say so, and none may see
// them apart: one gateway that is wrong is not enough against another one.
func (s situation) together(a, b string) bool {
	yes := false
	for _, x := range s.seen[a] {
		for _, y := range s.seen[b] {
			if x.gateway != y.gateway || x.place.Addr().Is4() != y.place.Addr().Is4() {
				continue
			}
			if x.place != y.place {
				return false
			}
			yes = true
		}
	}
	beside := func(gateway, node string) bool {
		return slices.ContainsFunc(s.seen[node], func(x sighting) bool { return slices.Contains(s.places[gateway], x.place) })
	}
	return yes || beside(a, b) || beside(b, a) ||
		slices.ContainsFunc(s.places[a], func(p netip.Prefix) bool { return slices.Contains(s.places[b], p) })
}

// site is what the machines behind one router share: its IPv4 address, or the IPv6 network it hands out.
func site(a netip.Addr) netip.Prefix {
	bits := 32
	if a.Is6() {
		bits = 64
	}
	prefix, _ := a.Prefix(bits)
	return prefix
}

// ask is where caller is to test callee, without addresses when it is not to. A private address is tried
// only behind the same router: elsewhere it is a stranger's. The public address of a gateway needs no
// test, as every node dials it already.
func (s situation) ask(caller, callee store.Node) ask {
	c := call{caller.ID, callee.ID}
	if c.caller == c.callee || callee.Wsl2Nat || s.connected[c.pair()] {
		return ask{}
	}
	together := s.together(c.caller, c.callee)
	out := ask{port: *callee.ListenPort}
	count := map[bool]int{}
	for _, a := range s.reported[c.callee] {
		public := a.Kind == apigen.AddressKindPublic.String()
		wanted := together
		if public {
			wanted = !s.gateways[c.callee]
		}
		count[public]++
		if wanted && count[public] <= maxTested && !slices.Contains(s.settled[c.pair()], a.Address) {
			out.addresses = append(out.addresses, a.Address)
		}
	}
	if out.addresses == nil {
		return ask{}
	}
	return out
}

// asks are all tests there are to make.
func (s situation) asks() map[call]ask {
	out := map[call]ask{}
	for _, caller := range s.nodes {
		for _, callee := range s.nodes {
			if a := s.ask(caller, callee); a.addresses != nil {
				out[call{caller.ID, callee.ID}] = a
			}
		}
	}
	return out
}

// asksOf are the tests that the agent of node is asked for, by the peer's id.
func (s situation) asksOf(node string) map[string]ask {
	out := map[string]ask{}
	at := slices.IndexFunc(s.nodes, func(n store.Node) bool { return n.ID == node })
	if at < 0 {
		return out
	}
	for _, peer := range s.nodes {
		if a := s.ask(s.nodes[at], peer); a.addresses != nil {
			out[peer.ID] = a
		}
	}
	return out
}

// peerTests are the same as the peer list has them.
func (s situation) peerTests(node string) map[string]*apigen.PeerTest {
	out := map[string]*apigen.PeerTest{}
	for peer, a := range s.asksOf(node) {
		addresses := make([]string, 0, len(a.addresses))
		for _, address := range a.addresses {
			addresses = append(addresses, address.String())
		}
		out[peer] = &apigen.PeerTest{Addresses: addresses, Port: a.port}
	}
	return out
}

// resuggest ends a write: it brings the gateways, the tests in the peer lists and the open suggestions up to date with
// what was written. was is the situation from before it. The answer is what is suggested now and is to be announced.
func (n *Nodes) resuggest(ctx context.Context, t *tx, was situation) ([]apigen.Suggestion, error) {
	s, err := readSituation(ctx, t.Queries)
	if err != nil {
		return nil, err
	}
	if err := t.touchGateways(ctx, was.public, s.public); err != nil {
		return nil, err
	}
	before := was.asks()
	asks := s.asks()
	for c, a := range asks {
		if !a.equal(before[c]) {
			if err := t.touch(ctx, c.callee); err != nil {
				return nil, err
			}
		}
	}
	for c := range before {
		if _, still := asks[c]; !still {
			if err := t.touch(ctx, c.callee); err != nil {
				return nil, err
			}
		}
	}

	tests, err := t.ListPassedTests(ctx)
	if err != nil {
		return nil, err
	}
	passed := map[call][]store.Test{}
	for _, test := range tests {
		c := call{test.NodeID, test.PeerID}
		if asks[c].wants(test) {
			passed[c] = append(passed[c], test)
		}
	}
	open := map[call]store.Suggestion{}
	for _, g := range s.suggestions {
		if g.State != apigen.SuggestionStateOpen.String() {
			continue
		}
		c := call{g.CallerID, g.CalleeID}
		if len(passed[c]) == 0 && len(passed[call{c.callee, c.caller}]) == 0 {
			if err := t.DeleteSuggestion(ctx, g.ID); err != nil {
				return nil, err
			}
			if err := t.tell(ctx, changeSuggestions, c.caller, c.callee); err != nil {
				return nil, err
			}
			continue
		}
		open[c.pair()] = g
	}
	var fresh []string
	for c, found := range passed {
		if c != s.direction(c.pair(), passed) {
			continue
		}
		best := found[0] // the fastest, but one that is suggested already stays
		old, known := open[c.pair()]
		for _, test := range found {
			if known && test.Address == old.Address {
				best = test
			}
		}
		row := store.PutSuggestionParams{ID: old.ID, CallerID: c.caller, CalleeID: c.callee, Address: best.Address, Port: best.Port,
			RoundTripMicros: *best.RoundTripMicros, TestedAt: best.TestedAt, CreatedAt: n.now()}
		if !known {
			id, err := uuid.NewRandomFromReader(n.Random)
			if err != nil {
				return nil, err
			}
			row.ID = id.String()
			news, err := n.isNews(ctx, t, c.pair(), row.Address)
			if err != nil {
				return nil, err
			}
			if news {
				fresh = append(fresh, row.ID)
			}
		}
		if err := t.PutSuggestion(ctx, row); err != nil {
			return nil, err
		}
		if !known || old.CallerID != row.CallerID || old.Address != row.Address || old.Port != row.Port { // not for each new measurement
			if err := t.tell(ctx, changeSuggestions, c.caller, c.callee); err != nil {
				return nil, err
			}
		}
	}
	if fresh == nil {
		return nil, nil
	}
	all, err := suggestions(ctx, t.Queries)
	return slices.DeleteFunc(all, func(g apigen.Suggestion) bool { return !slices.Contains(fresh, g.ID) }), err
}

// A pair is announced at most once at an address, and maxAnnouncements times in all, within announceEvery.
const (
	announceEvery    = 24 * time.Hour
	maxAnnouncements = 3
)

// isNews reports whether a pair is to be announced at this address, and notes that it is now.
func (n *Nodes) isNews(ctx context.Context, t *tx, pair call, address netip.Addr) (bool, error) {
	if err := t.DeleteAnnouncementsUntil(ctx, n.now().Add(-announceEvery)); err != nil {
		return false, err
	}
	added, err := t.InsertAnnouncement(ctx, store.InsertAnnouncementParams{OneID: pair.caller, OtherID: pair.callee, Address: address, AnnouncedAt: n.now(), Most: maxAnnouncements})
	return added > 0, err
}

// direction is who calls in a pair. One direction is enough. When both work, a gateway is called, as it
// stays where it is, and else the node with the lower id calls.
func (s situation) direction(pair call, passed map[call][]store.Test) call {
	back := call{pair.callee, pair.caller}
	switch {
	case len(passed[pair]) == 0:
		return back
	case len(passed[back]) == 0:
		return pair
	case s.gateways[pair.caller] && !s.gateways[pair.callee]:
		return back
	}
	return pair
}

// Suggestions are all there are, the newest first.
func (n *Nodes) Suggestions(ctx context.Context) (out []apigen.Suggestion, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		out, err = suggestions(ctx, q)
		return err
	})
	return out, err
}

func suggestions(ctx context.Context, q *store.Queries) ([]apigen.Suggestion, error) {
	refs, err := references(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListSuggestions(ctx)
	if err != nil {
		return nil, err
	}
	out := []apigen.Suggestion{}
	for _, g := range rows {
		state, err := apigen.ParseSuggestionState(g.State)
		if err != nil {
			return nil, err
		}
		out = append(out, apigen.Suggestion{ID: g.ID, Caller: refs[g.CallerID], Callee: refs[g.CalleeID], Address: g.Address.String(), Port: g.Port,
			RoundTripMicros: g.RoundTripMicros, TestedAt: g.TestedAt, State: state, CreatedAt: g.CreatedAt, DecidedBy: g.DecidedBy, DecidedAt: g.DecidedAt})
	}
	return out, nil
}

// decide ends an open suggestion.
func (n *Nodes) decide(ctx context.Context, t *tx, id string, state apigen.SuggestionState, by string) (store.Suggestion, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return store.Suggestion{}, ErrUnknownSuggestion
	}
	row, err := t.GetSuggestion(ctx, parsed.String())
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrUnknownSuggestion
	}
	if err != nil {
		return row, err
	}
	if row.State != apigen.SuggestionStateOpen.String() {
		return row, ErrNotOpen
	}
	n.Log.InfoContext(ctx, "a suggestion is decided", "suggestion", row.ID, "state", state, "caller", row.CallerID, "callee", row.CalleeID, "address", row.Address, "by", by)
	if err := t.tell(ctx, changeSuggestions, row.CallerID, row.CalleeID); err != nil {
		return row, err
	}
	return row, t.DecideSuggestion(ctx, store.DecideSuggestionParams{ID: row.ID, State: state.String(), By: by, At: n.now()})
}

// Accept makes the direct connection of a suggestion.
func (n *Nodes) Accept(ctx context.Context, id, by string) (out apigen.DirectConnection, err error) {
	err = n.write(ctx, func(t *tx) error {
		row, err := n.decide(ctx, t, id, apigen.SuggestionStateAccepted, by)
		if err != nil {
			return err
		}
		out, err = n.connect(ctx, t, store.InsertDirectConnectionParams{
			CallerID: row.CallerID, CalleeID: row.CalleeID, Address: row.Address, Port: nil, WasReported: true, DefinedBy: by, DefinedAt: n.now(),
		})
		return err
	})
	return out, err
}

// Dismiss turns a suggestion down. It holds for every address that the two nodes report now.
func (n *Nodes) Dismiss(ctx context.Context, id, by string) (out apigen.Suggestion, err error) {
	err = n.write(ctx, func(t *tx) error {
		row, err := n.decide(ctx, t, id, apigen.SuggestionStateDismissed, by)
		if err != nil {
			return err
		}
		all, err := suggestions(ctx, t.Queries)
		if err != nil {
			return err
		}
		out = all[slices.IndexFunc(all, func(g apigen.Suggestion) bool { return g.ID == row.ID })]
		return nil
	})
	return out, err
}
