package nodes

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The refusals of the mirrors.
var (
	ErrNoMirror   = refusal("no-mirror", "the agent of this node says nothing of its mirror: it is from before nodes-18, or the node has no Docker")
	ErrNotManaged = refusal("not-managed", "the runner of qits-system has the mirror of this node: use qits targets reset-mirror")
)

const (
	mirrorRepository = "qits/qits-mirror-node-go"
	mirrorSecret     = "QITS_MIRROR_NODE_CLIENT_SECRET" //nolint:gosec // its name
	maxMirrorText    = 1000
)

var mirrorVersion = regexp.MustCompile(`^\d{4}\.\d{3,4}\.\d{1,6}$`)

// MirrorClients makes and ends the clients at qits-idp that the mirrors read with.
type MirrorClients interface {
	Commission(ctx context.Context, node string) (id, secret string, err error)
	// Decommission is fine too when there is no such client any more.
	Decommission(ctx context.Context, id string) error
}

func (n *Nodes) registry() string { return "registry.qits." + n.Domain + "/" }

// mirrorImage is what the agent of a node is to run.
func (n *Nodes) mirrorImage(m store.NodeMirror) string {
	return n.registry() + mirrorRepository + ":" + cmp.Or(deref(m.Version), n.MirrorVersion)
}

func mirrorResets(m store.NodeMirror) apigen.MirrorResets {
	return apigen.MirrorResets{Git: m.ResetGit, Packages: m.ResetPackages, Images: m.ResetImages}
}

// nodeMirror is the row of a node, or what a node without one is: the runner of qits-system has its mirror.
func nodeMirror(ctx context.Context, q *store.Queries, node string) (store.NodeMirror, error) {
	rows, err := q.ListNodeMirrors(ctx, &node)
	if err != nil || len(rows) == 0 {
		return store.NodeMirror{NodeID: node, Manager: apigen.MirrorManagerRunner.String()}, err
	}
	return rows[0], nil
}

// wantedMirror is nil for a node that was never switched: its agent then has nothing to do with the mirror.
func (n *Nodes) wantedMirror(ctx context.Context, q *store.Queries, node string) (*apigen.WantedMirror, error) {
	m, err := nodeMirror(ctx, q, node)
	if err != nil || m.SwitchedAt == nil {
		return nil, err
	}
	manager, err := apigen.ParseMirrorManager(m.Manager)
	if err != nil {
		return nil, err
	}
	at := func(app, path string) string { return "https://" + app + ".qits." + n.Domain + path }
	out := &apigen.WantedMirror{Manager: manager, Image: n.mirrorImage(m), SecretNames: []string{mirrorSecret}, Sealed: nil, SealedFor: nil, Resets: mirrorResets(m),
		// The bases are those that qits-system gives its runner: the mirror adds the rest of the paths.
		Environment: map[string]string{
			"QITS_MIRROR_NODE_TOKEN_URL": at("idp", "/idp/token"), "QITS_MIRROR_NODE_GITHOST_URL": at("githost", "/git"), "QITS_MIRROR_NODE_EVENTS_URL": at("events", ""),
			"QITS_MIRROR_NODE_PROJECTS_URL": at("projects", ""), "QITS_MIRROR_NODE_REGISTRY_URL": at("registry", ""), "QITS_MIRROR_NODE_GO_MODULE_PREFIX": "qits." + n.Domain,
		}}
	c, err := q.GetMirrorClient(ctx, node)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	text := base64.StdEncoding.EncodeToString(c.Sealed)
	out.Environment["QITS_MIRROR_NODE_CLIENT_ID"], out.Sealed, out.SealedFor = c.ClientID, &text, &c.SealedFor
	return out, nil
}

// cleanMirror checks what a report says of the mirror, as cleanReport does with the rest.
func cleanMirror(m *apigen.ReportedMirror) error {
	if m == nil {
		return nil
	}
	if m.Manager.IsZero() || m.State.IsZero() {
		return Invalid("mirror lacks its manager or state")
	}
	if min(m.Resets.Git, m.Resets.Packages, m.Resets.Images) < 0 {
		return Invalid("resets of mirror has a negative number")
	}
	m.Container, m.StatusVolume, m.Directory = shortened(m.Container, 255), shortened(m.StatusVolume, 255), shortened(m.Directory, 255)
	m.Image, m.Client, m.StartedAt = oneLine(m.Image, 512), oneLine(m.Client, 255), moment(m.StartedAt)
	m.ResetWaits, m.Problem = oneLine(m.ResetWaits, maxMirrorText), oneLine(m.Problem, maxMirrorText)
	if a := m.Addresses; a != nil {
		a.Git, a.Packages, a.Images = shortened(a.Git, 255), shortened(a.Packages, 255), shortened(a.Images, 255)
	}
	if r := m.Replacement; r != nil {
		r.Image, r.Waits = shortened(r.Image, 512), shortened(r.Waits, maxMirrorText)
	}
	if f := m.Failed; f != nil {
		f.Image, f.Why = shortened(f.Image, 512), shortened(f.Why, maxMirrorText)
	}
	return nil
}

func reportedMirror(m store.NodeMirror) (out *apigen.ReportedMirror, err error) {
	if m.Report != nil {
		err = json.Unmarshal(m.Report, &out)
	}
	return out, err
}

// takeMirror takes over what a report says of the mirror. Consumers are told of what matters to them: whether it serves, and where.
func (n *Nodes) takeMirror(ctx context.Context, w *work, node string, r *apigen.ReportedMirror) error {
	m, err := nodeMirror(ctx, w.Queries, node)
	if err != nil {
		return err
	}
	was, err := reportedMirror(m)
	if err != nil || was == nil && r == nil {
		return err
	}
	var raw []byte
	if r != nil {
		if raw, err = json.Marshal(r); err != nil {
			return err
		}
	}
	if err := w.PutMirrorReport(ctx, store.PutMirrorReportParams{NodeID: node, Report: raw}); err != nil {
		return err
	}
	if was != nil && r != nil && was.Manager == r.Manager && was.Serves == r.Serves && same(was.Addresses, r.Addresses) {
		return nil
	}
	return w.PutUntold(ctx, store.PutUntoldParams{NodeID: node, Change: string(changeReport), Hurry: false})
}

// saysNow is whether what an agent last reported of its Docker is of the last minute. The call for the list is no word about it: an agent that returns makes it before its first report.
func saysNow(a store.DockerAgent, now time.Time) bool {
	return fresh(a.LastCallAt, now) && fresh(a.ReportedAt, now)
}

func (n *Nodes) mirrorView(node store.Node, m store.NodeMirror, agent store.DockerAgent) (none apigen.NodeMirror, _ error) {
	manager, err := apigen.ParseMirrorManager(m.Manager)
	if err != nil {
		return none, err
	}
	reported, err := reportedMirror(m)
	if err != nil {
		return none, err
	}
	return apigen.NodeMirror{Node: apigen.NodeRef{ID: node.ID, Target: node.TargetName}, Manager: manager, Image: n.mirrorImage(m), Version: m.Version, SwitchedAt: m.SwitchedAt,
		Resets: mirrorResets(m), Serves: reported != nil && reported.State == apigen.MirrorStateServes && saysNow(agent, n.now()), LastCallAt: agent.LastCallAt, Reported: reported}, nil
}

// Mirrors are those of every node, in the order of List.
func (n *Nodes) Mirrors(ctx context.Context) ([]apigen.NodeMirror, error) {
	out := []apigen.NodeMirror{}
	err := n.read(ctx, func(q *store.Queries) error {
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		nodes = slices.DeleteFunc(nodes, isPublicEndpoint)
		rows, err := q.ListNodeMirrors(ctx, nil)
		if err != nil {
			return err
		}
		agents, err := q.ListDockerAgents(ctx)
		if err != nil {
			return err
		}
		byNode, mirrors := map[string]store.DockerAgent{}, map[string]store.NodeMirror{}
		for _, a := range agents {
			byNode[a.NodeID] = a
		}
		for _, m := range rows {
			mirrors[m.NodeID] = m
		}
		for _, node := range nodes {
			m, ok := mirrors[node.ID]
			if !ok {
				m = store.NodeMirror{NodeID: node.ID, Manager: apigen.MirrorManagerRunner.String()}
			}
			v, err := n.mirrorView(node, m, byNode[node.ID])
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

func (n *Nodes) mirrorOf(ctx context.Context, q *store.Queries, node store.Node) (out apigen.NodeMirror, err error) {
	m, err := nodeMirror(ctx, q, node.ID)
	if err != nil {
		return out, err
	}
	agent, err := q.GetDockerAgent(ctx, node.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	return n.mirrorView(node, m, agent)
}

// Mirror is the one of a node.
func (n *Nodes) Mirror(ctx context.Context, target string) (out apigen.NodeMirror, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err == nil {
			out, err = n.mirrorOf(ctx, q, node)
		}
		return err
	})
	return out, err
}

func (n *Nodes) changeMirror(ctx context.Context, target string, do func(w *work, node store.Node, m store.NodeMirror) error) (out apigen.NodeMirror, err error) {
	err = n.work(ctx, func(w *work) error {
		node, err := find(ctx, w.Queries, target)
		if err != nil {
			return err
		}
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		m, err := nodeMirror(ctx, w.Queries, node.ID)
		if err == nil {
			err = do(w, node, m)
		}
		if err == nil {
			out, err = n.mirrorOf(ctx, w.Queries, node)
		}
		return err
	})
	return out, err
}

// SwitchMirror says who is to run the mirror of a node, and with a version which one.
func (n *Nodes) SwitchMirror(ctx context.Context, target string, s apigen.MirrorSwitch, by string) (apigen.NodeMirror, error) {
	version := orNil(deref(s.Version))
	switch {
	case s.Manager.IsZero():
		return apigen.NodeMirror{}, Invalid("manager is missing: agent or runner")
	case version != nil && !mirrorVersion.MatchString(*version):
		return apigen.NodeMirror{}, Invalid("version is %.20q, and no release such as 2026.1228.125425", *version)
	case version != nil && s.Manager == apigen.MirrorManagerRunner:
		return apigen.NodeMirror{}, Invalid("version is for a mirror of the agent: for that of the runner use qits targets mirror-image")
	}
	return n.changeMirror(ctx, target, func(w *work, node store.Node, m store.NodeMirror) error {
		if m.Manager == s.Manager.String() && same(m.Version, version) {
			return nil
		}
		if m.Report == nil && s.Manager == apigen.MirrorManagerAgent {
			return ErrNoMirror // whoever cannot say how it is cannot run it
		}
		if _, err := w.change(ctx, node.ID); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the mirror of a node is switched", "node", node.ID, "target", node.TargetName, "manager", s.Manager, "version", deref(version), "by", by)
		if err := w.SwitchNodeMirror(ctx, store.SwitchNodeMirrorParams{NodeID: node.ID, Manager: s.Manager.String(), Version: version, Now: n.now()}); err != nil {
			return err
		}
		if s.Manager != apigen.MirrorManagerRunner {
			return nil
		}
		done, err := mirrorDone(m) // a reset that waits does not wait for the next switch to the agent
		if err != nil {
			return err
		}
		return setResets(ctx, w, m, done)
	})
}

// mirrorDone are the resets of a node of which none is open: those that its agent has done, or all when it says nothing.
func mirrorDone(m store.NodeMirror) (apigen.MirrorResets, error) {
	r, err := reportedMirror(m)
	if err != nil || r == nil {
		return mirrorResets(m), err
	}
	return r.Resets, nil
}

func setResets(ctx context.Context, w *work, m store.NodeMirror, to apigen.MirrorResets) error {
	return w.SetMirrorResets(ctx, store.SetMirrorResetsParams{NodeID: m.NodeID, Git: to.Git, Packages: to.Packages, Images: to.Images})
}

// partOf is the count of a part, nil when there is no such part.
func partOf(r *apigen.MirrorResets, part apigen.MirrorPart) *int64 {
	switch part {
	case apigen.MirrorPartGit:
		return &r.Git
	case apigen.MirrorPartPackages:
		return &r.Packages
	case apigen.MirrorPartImages:
		return &r.Images
	}
	return nil
}

var errNoPart = Invalid("part is missing: git, packages or images")

// ResetMirror has the agent of a node empty a part of its mirror.
func (n *Nodes) ResetMirror(ctx context.Context, target string, part apigen.MirrorPart, by string) (apigen.NodeMirror, error) {
	var none apigen.MirrorResets
	if partOf(&none, part) == nil {
		return apigen.NodeMirror{}, errNoPart
	}
	return n.changeMirror(ctx, target, func(w *work, node store.Node, m store.NodeMirror) error {
		if m.Manager != apigen.MirrorManagerAgent.String() {
			return ErrNotManaged
		}
		done, err := mirrorDone(m)
		if err != nil {
			return err
		}
		if _, err := w.change(ctx, node.ID); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a part of the mirror of a node is to be emptied", "node", node.ID, "target", node.TargetName, "part", part, "by", by)
		to := mirrorResets(m)
		count := partOf(&to, part)
		*count = max(*count, *partOf(&done, part)) + 1 // the agent may have done one that was taken back at that moment
		return setResets(ctx, w, m, to)
	})
}

// TakeBackMirrorReset has the agent of a node not empty a part that it has not emptied yet. Without such a reset it changes nothing.
func (n *Nodes) TakeBackMirrorReset(ctx context.Context, target string, part apigen.MirrorPart, by string) (apigen.NodeMirror, error) {
	var none apigen.MirrorResets
	if partOf(&none, part) == nil {
		return apigen.NodeMirror{}, errNoPart
	}
	return n.changeMirror(ctx, target, func(w *work, node store.Node, m store.NodeMirror) error {
		if m.Report == nil {
			return ErrNoMirror // nobody knows which ones are done
		}
		done, err := mirrorDone(m)
		if err != nil {
			return err
		}
		to := mirrorResets(m)
		count, is := partOf(&to, part), *partOf(&done, part)
		if *count <= is {
			return nil
		}
		if _, err := w.change(ctx, node.ID); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the reset of a part of the mirror of a node is taken back", "node", node.ID, "target", node.TargetName, "part", part, "by", by)
		*count = is
		return setResets(ctx, w, m, to)
	})
}

// KeepMirrorClients gives each mirror that an agent runs a client at qits-idp, until ctx ends.
func (n *Nodes) KeepMirrorClients(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if err := n.TendMirrorClients(ctx); err != nil && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "the clients of the mirrors cannot be made or ended now", "error", err)
		}
	}
}

// TendMirrorClients makes the clients that are missing, and ends those that no mirror uses any more. The calls of qits-idp are in no transaction, so two tasks can do the same:
// then one of the two clients is ended again.
func (n *Nodes) TendMirrorClients(ctx context.Context) error {
	if n.MirrorClients == nil {
		return nil
	}
	var mirrors []store.NodeMirror
	var clients []store.MirrorClient
	agents := map[string]store.DockerAgent{}
	if err := n.read(ctx, func(q *store.Queries) (err error) {
		if mirrors, err = q.ListNodeMirrors(ctx, nil); err != nil {
			return err
		}
		if clients, err = q.ListMirrorClients(ctx); err != nil {
			return err
		}
		all, err := q.ListDockerAgents(ctx)
		for _, a := range all {
			agents[a.NodeID] = a
		}
		return err
	}); err != nil {
		return err
	}
	current, byNode := map[string]store.MirrorClient{}, map[string]store.NodeMirror{}
	for _, c := range clients {
		if c.Current {
			current[c.NodeID] = c
		}
	}
	var failed []error
	for _, m := range mirrors {
		byNode[m.NodeID] = m
		key := deref(agents[m.NodeID].SealingKey)
		if m.Manager == apigen.MirrorManagerAgent.String() && key != "" && current[m.NodeID].SealedFor != key {
			failed = append(failed, n.commissionMirror(ctx, m.NodeID, key))
		}
	}
	for _, c := range clients {
		m, known := byNode[c.NodeID]
		if known {
			done, err := mirrorLeft(c, m)
			if err != nil {
				return err
			}
			if !done || !saysNow(agents[c.NodeID], n.now()) {
				continue
			}
		}
		failed = append(failed, n.endMirrorClient(ctx, c))
	}
	return errors.Join(failed...)
}

// mirrorLeft reports whether no mirror of the node uses a client any more, and none will.
func mirrorLeft(c store.MirrorClient, m store.NodeMirror) (bool, error) {
	if c.Current && m.Manager == apigen.MirrorManagerAgent.String() {
		return false, nil
	}
	r, err := reportedMirror(m)
	if err != nil || r == nil {
		return false, err
	}
	if r.Manager != apigen.MirrorHolderAgent {
		return true, nil
	}
	// While another one is tried, the one before may come back.
	return !c.Current && deref(r.Client) != c.ClientID && r.State == apigen.MirrorStateServes && r.Replacement == nil, nil
}

func (n *Nodes) commissionMirror(ctx context.Context, node, key string) error {
	id, secret, err := n.MirrorClients.Commission(ctx, node)
	if err != nil {
		return err
	}
	login := apigen.ContainerRegistryLogin{Username: id, Password: secret}
	box, err := closeFor(n.Random, key, map[string]any{"secrets": map[string]string{mirrorSecret: secret}, "registryLogin": login})
	used := false
	if err == nil {
		err = n.work(ctx, func(w *work) error {
			m, err := nodeMirror(ctx, w.Queries, node)
			if err != nil {
				return err
			}
			agent, err := w.GetDockerAgent(ctx, node)
			if err != nil {
				return err
			}
			was, err := w.GetMirrorClient(ctx, node)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if m.Manager != apigen.MirrorManagerAgent.String() || deref(agent.SealingKey) != key || was.SealedFor == key {
				return nil // switched back, or another task was faster
			}
			if err := w.RetireMirrorClient(ctx, node); err != nil {
				return err
			}
			if err := w.PutMirrorClient(ctx, store.PutMirrorClientParams{ClientID: id, NodeID: node, Current: true, Sealed: box.box, SealedFor: key, CreatedAt: n.now()}); err != nil {
				return err
			}
			used = true
			_, err = w.change(ctx, node)
			return err
		})
	}
	if err == nil && used {
		n.Log.InfoContext(ctx, "the mirror of a node has a client", "node", node, "client", id)
		return nil
	}
	return errors.Join(err, n.MirrorClients.Decommission(context.WithoutCancel(ctx), id))
}

// endMirrorClient ends one at qits-idp, and forgets it then.
func (n *Nodes) endMirrorClient(ctx context.Context, c store.MirrorClient) error {
	gone := false
	err := n.work(ctx, func(w *work) error { // it may have been switched to the agent again
		if !c.Current {
			gone = true
			return nil
		}
		m, err := nodeMirror(ctx, w.Queries, c.NodeID)
		if err != nil || m.Manager == apigen.MirrorManagerAgent.String() {
			return err
		}
		gone = true
		return w.RetireMirrorClient(ctx, c.NodeID)
	})
	if err != nil || !gone {
		return err
	}
	if err := n.MirrorClients.Decommission(ctx, c.ClientID); err != nil {
		return err
	}
	n.Log.InfoContext(ctx, "a client that no mirror uses any more is ended", "node", c.NodeID, "client", c.ClientID)
	return store.New(n.Pool).DeleteMirrorClient(ctx, c.ClientID)
}

// imageName is the full name of an image with a tag or a sha256 digest.
var imageName = regexp.MustCompile(`^(?:[a-zA-Z0-9._-]+(?::[0-9]+)?/)?[a-zA-Z0-9._-]+(?:/[a-zA-Z0-9._-]+)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}|@sha256:[0-9a-f]{64})$`)

// ImagePins are the images that the agents run, are to run or can go back to, and those of machines that were removed within a day, for the clean-up of the registry.
func (n *Nodes) ImagePins(ctx context.Context) (apigen.ImagePins, error) {
	out := apigen.ImagePins{GeneratedAt: n.now(), Pins: []apigen.ImagePin{}}
	type name struct{ image, version string }
	pins := map[name]map[apigen.ImagePinTarget]bool{}
	add := func(image, target string, reason apigen.ImagePinReason) {
		if image == "" {
			return
		}
		image, versions := named(strings.TrimPrefix(image, n.registry()))
		for _, version := range versions {
			at := name{image, version}
			if pins[at] == nil {
				pins[at] = map[apigen.ImagePinTarget]bool{}
			}
			pins[at][apigen.ImagePinTarget{Name: target, Reason: reason}] = true
		}
	}
	err := n.read(ctx, func(q *store.Queries) error {
		rows, err := q.ListAgentImages(ctx)
		if err != nil {
			return err
		}
		for _, r := range rows {
			reason, err := apigen.ParseImagePinReason(r.Reason)
			if err != nil {
				return err
			}
			add(r.Image, r.TargetName, reason)
		}
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for _, node := range nodes {
			names[node.ID] = node.TargetName
		}
		mirrors, err := q.ListNodeMirrors(ctx, nil)
		if err != nil {
			return err
		}
		for _, m := range mirrors {
			if m.Manager == apigen.MirrorManagerAgent.String() {
				add(n.mirrorImage(m), names[m.NodeID], apigen.ImagePinReasonPinned)
			}
			r, err := reportedMirror(m)
			if err != nil {
				return err
			}
			if r != nil && r.Manager == apigen.MirrorHolderAgent {
				add(deref(r.Image), names[m.NodeID], apigen.ImagePinReasonRunning)
			}
		}
		removed, err := q.ListRemovedImages(ctx, store.ListRemovedImagesParams{Since: n.now().Add(-removedImagesFor), Node: nil})
		if err != nil {
			return err
		}
		for _, r := range removed {
			images, err := imagesOf(r.Images)
			if err != nil {
				return err
			}
			for _, im := range images {
				for _, image := range slices.Concat(im.Tags, im.Digests) {
					if imageName.MatchString(image) { // whatever a machine once said must not make this answer useless
						add(image, r.TargetName, apigen.ImagePinReasonRemoved)
					}
				}
			}
		}
		return nil
	})
	if err == nil && n.GlancesImage != "" {
		add(n.GlancesImage, "nodes-control", apigen.ImagePinReasonPinned)
	}
	for at, targets := range pins {
		out.Pins = append(out.Pins, apigen.ImagePin{Image: at.image, Version: at.version, Targets: slices.SortedFunc(maps.Keys(targets), func(a, b apigen.ImagePinTarget) int {
			return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Reason.String(), b.Reason.String()))
		})})
	}
	slices.SortFunc(out.Pins, func(a, b apigen.ImagePin) int {
		return cmp.Or(strings.Compare(a.Image, b.Image), strings.Compare(a.Version, b.Version))
	})
	return out, err
}

// named splits the name of an image from its tag and its digest: with both, either may be all that a registry has of it. Without any it is latest.
func named(image string) (name string, versions []string) {
	name, digest, _ := strings.Cut(image, "@")
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name, versions = name[:i], append(versions, name[i+1:])
	}
	if digest != "" {
		versions = append(versions, digest)
	}
	if len(versions) == 0 {
		versions = []string{"latest"}
	}
	return name, versions
}
