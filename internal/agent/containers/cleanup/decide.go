package cleanup

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	// newestLonger is how many times as long the newest image of a repository stays: the next start most likely needs it.
	newestLonger = 7
	// labelID is on everything that this agent makes.
	labelID = "qits.nodes.id"
)

// view is what Docker has at one moment.
type view struct {
	images     []engine.ListedImage
	containers []engine.Container
	// services are the images of all services of the swarm as they are, before those that they had until their last update. Only a manager knows them.
	services, before []string
	// swarm is the ID of the swarm that this node is a manager of, else "". Only then the networks are there: those of the swarm that an agent made in it. attached are the names and IDs of all
	// that a service has, or had until its last update.
	swarm    string
	networks []engine.Network
	attached map[string]bool
}

// made are the networks of the swarm that an agent made for a service, which the label alone does not say: somebody can have copied it.
func made(all []engine.Network, swarm string) []engine.Network {
	return slices.DeleteFunc(slices.Clone(all), func(n engine.Network) bool {
		return n.Scope != "swarm" || n.Labels[labelID] != containers.MadeID(swarm, containers.MadeNetwork, n.Name)
	})
}

// needed are the names and IDs of the networks that something has or will have: a service, a container of anybody, also one that does not run, or something that the control service knows.
func needed(v view, l *control.WantedList) map[string]bool {
	out := maps.Clone(v.attached)
	if out == nil {
		out = map[string]bool{}
	}
	for _, c := range v.containers {
		for _, n := range c.Networks {
			out[n] = true
		}
	}
	for _, name := range l.Cleanup.Networks {
		out[name] = true
	}
	return out
}

// counters are what the notes have of each thing. Nothing here changes one that is there.
type counters struct {
	// Ours are the images that were the platform's when they last had a name.
	Ours map[string]bool `json:"ours"`
	// Unused are the seconds for which each thing was watched and not used. One that is used is not in it.
	Unused map[string]int64 `json:"unused"`
	// Seen says in which order the images came here, also those that are not ours: a higher number came later, and those of one look have the same. The notes of the first release with a cleanup have none.
	Seen map[string]int64 `json:"seen"`
}

// thing is a FoundThing, and what is needed to remove it.
type thing struct {
	control.FoundThing
	image engine.ListedImage
}

func key(kind, id string) string { return kind + " " + id }

func (t thing) key() string { return key(t.Kind, t.ID) }

// after is what the counters are with a view, so many seconds after the last one. A thing that was in use then, or was not there, begins at 0. Whether a container is unknown, or a network
// is needed, can only be said while the list is confirmed: else its counter stands still.
func (c counters) after(v view, l *control.WantedList, passed int64, confirmed bool) counters {
	next := counters{Ours: marked(v.images, l.Cleanup.ImagePrefixes, c.Ours), Unused: map[string]int64{}, Seen: numbered(v.images, c.Seen)}
	count := func(k string, by int64) {
		if n, known := c.Unused[k]; known {
			next.Unused[k] = n + max(by, 0)
		} else {
			next.Unused[k] = 0
		}
	}
	used, before := inUse(v, l)
	for _, i := range v.images {
		if next.Ours[i.ID] && !used[i.ID] && !before[i.ID] {
			count(key(control.CleanupImage, i.ID), passed)
		}
	}
	for _, one := range v.containers {
		k := key(control.CleanupContainer, one.ID)
		if !unknown(one, l) {
			continue
		}
		if confirmed {
			count(k, passed)
		} else if _, known := c.Unused[k]; known {
			count(k, 0)
		}
	}
	networksConfirmed := confirmed && !l.Cleanup.KeepNetworks
	has := needed(v, l)
	for _, n := range v.networks {
		k := key(control.CleanupNetwork, n.ID)
		if has[n.ID] || has[n.Name] {
			continue
		}
		if networksConfirmed {
			count(k, passed)
		} else if _, known := c.Unused[k]; known {
			count(k, 0)
		}
	}
	return next
}

// between is what the counters are at a removal, between two looks: what is used by now is not in them any more, and what is new begins only with the next look, which adds the whole time since
// the last one to all that it finds here.
func (c counters) between(v view, l *control.WantedList, confirmed bool) counters {
	next := c.after(v, l, 0, confirmed)
	maps.DeleteFunc(next.Unused, func(k string, _ int64) bool { _, known := c.Unused[k]; return !known })
	return next
}

// numbered gives each image that is new here the next number. No clock is needed for that, and the date of the build says nothing: it is 1970-01-01 for all that are built reproducibly.
func numbered(images []engine.ListedImage, before map[string]int64) map[string]int64 {
	highest := int64(0)
	for _, n := range before {
		highest = max(highest, n)
	}
	out := map[string]int64{}
	for _, i := range images {
		n, known := before[i.ID]
		if !known {
			n = highest + 1
		}
		out[i.ID] = n
	}
	return out
}

// marked are the images that are ours: every name begins with a prefix, or there is no name any more and the image was ours before.
func marked(images []engine.ListedImage, prefixes []string, before map[string]bool) map[string]bool {
	ours := map[string]bool{}
	for _, i := range images {
		names := i.Names()
		if len(names) == 0 && before[i.ID] || len(names) > 0 && allBegin(names, prefixes...) {
			ours[i.ID] = true
		}
	}
	return ours
}

func allBegin(names []string, prefixes ...string) bool {
	return !slices.ContainsFunc(names, func(name string) bool {
		return !slices.ContainsFunc(prefixes, func(p string) bool { return p != "" && strings.HasPrefix(name, p) })
	})
}

// unknown is a container of this agent that does not run and that no list has. What the list wants removed is for the loop of the containers.
func unknown(c engine.Container, l *control.WantedList) bool {
	if c.Labels["qits.nodes.terminal"] != "" {
		return false
	}
	id, labelled := c.Labels[labelID]
	_, task := c.Labels[engine.LabelTaskID]
	if !labelled || task || !slices.Contains([]string{engine.StateExited, engine.StateCreated, engine.StateDead}, c.State) {
		return false
	}
	return !slices.ContainsFunc(l.Containers, func(w control.WantedContainer) bool { return w.ID == id }) &&
		!slices.ContainsFunc(l.Removals, func(r control.Removal) bool { return r.Kind == control.RemoveContainer && r.ID == id })
}

// inUse are the images that something has: a container of anybody, also one that does not run, a container or a service that is wanted, or a service of the swarm. before are those that a service had until its last
// update: a rollback needs them.
func inUse(v view, l *control.WantedList) (used, before map[string]bool) {
	used, before = map[string]bool{}, map[string]bool{}
	for _, c := range v.containers {
		used[c.ImageID] = true
	}
	now, then := users(v, l), []reference(nil)
	for _, name := range v.before {
		then = append(then, refer(name))
	}
	for _, i := range v.images {
		var names []reference
		for _, name := range i.Names() {
			names = append(names, refer(name))
		}
		means := func(r reference) bool { return r.means(i.ID, names) }
		if slices.ContainsFunc(now, means) {
			used[i.ID] = true
		}
		if slices.ContainsFunc(then, means) {
			before[i.ID] = true
		}
	}
	return used, before
}

// users are the names by which a container, the wanted list or a service has its image.
func users(v view, l *control.WantedList) (names []reference) {
	for _, c := range v.containers {
		names = append(names, refer(c.Image))
	}
	for _, w := range l.Containers {
		if w.Wanted != control.WantedEnded {
			names = append(names, refer(w.Spec.Image))
		}
	}
	for _, s := range l.Services { // Swarm has it only once it is made, and has its new image only once it is updated
		if s.Wanted == control.WantedRunning && s.Definition != nil {
			names = append(names, refer(s.Definition.Image))
		}
	}
	for _, name := range v.services {
		names = append(names, refer(name))
	}
	return names
}

// reference is a name of an image, taken apart as far as it is one.
type reference struct {
	raw, repository, tag, digest string
}

func refer(name string) reference {
	r := reference{raw: name}
	if p, err := engine.ParseReference(name); err == nil && !engine.IsImageID(name) {
		r.repository, r.tag, r.digest = p.Familiar(), p.Tag, p.Digest
	}
	return r
}

// means reports whether a name can stand for the image with this ID and these names. When in doubt it does: with a tag and a digest one of them is enough, and a digest is the same content in
// every repository. With the containerd store the ID is the digest.
func (r reference) means(id string, names []reference) bool {
	if r.raw == "" {
		return false
	}
	hex := strings.TrimPrefix(id, "sha256:")
	if r.digest != "" && r.digest == id || strings.HasPrefix(hex, strings.TrimPrefix(r.raw, "sha256:")) {
		return true
	}
	return slices.ContainsFunc(names, func(n reference) bool {
		return r.raw == n.raw || r.digest != "" && r.digest == n.digest || r.tag != "" && r.tag == n.tag && r.repository == n.repository
	})
}

func repositories(names []string) map[string]bool {
	out := map[string]bool{}
	for _, name := range names {
		if r := refer(name); r.repository != "" {
			out[r.repository] = true
		}
	}
	return out
}

// served are the repositories of which a service of the swarm has an image here.
func served(v view) map[string]bool {
	names := slices.Clone(v.services)
	for _, c := range v.containers {
		_, task := c.Labels[engine.LabelTaskID]
		_, service := c.Labels[engine.LabelServiceName]
		if !task && !service {
			continue
		}
		names = append(names, c.Image)
		for _, i := range v.images {
			if i.ID == c.ImageID { // Docker gives the ID for the name once another image has that
				names = append(names, i.Names()...)
			}
		}
	}
	return repositories(names)
}

// judge says of everything that is ours what becomes of it. After a way back, or when a newer version was pulled and does not run, the newest unused image is not the one before that which runs:
// so the newest version below the running one stays too. c are the counters after the view.
func judge(v view, l *control.WantedList, c counters) []thing {
	used, before := inUse(v, l)
	ours := func(i engine.ListedImage) bool { return c.Ours[i.ID] }
	free := func(i engine.ListedImage) bool { return ours(i) && !used[i.ID] }
	stays, late := maps.Clone(before), map[string]bool{}
	has, running := served(v), versionsInUse(v, l, used)
	for repository, ids := range newest(v.images, c.Seen, free) {
		if has[repository] {
			maps.Copy(stays, ids)
		}
	}
	for repository, most := range running {
		if has[repository] {
			maps.Copy(stays, newestBelow(v.images, repository, most, free))
		}
	}
	for _, ids := range newest(v.images, c.Seen, ours) {
		maps.Copy(late, ids)
	}

	limit := l.Cleanup.UnusedForSeconds
	var out []thing
	for _, i := range v.images {
		if !ours(i) {
			continue
		}
		t := thing{image: i, FoundThing: control.FoundThing{Kind: control.CleanupImage, ID: i.ID, Name: i.ID, State: control.CleanupWaiting, SizeBytes: known(i.Size)}}
		if names := i.Names(); len(names) > 0 {
			t.Name = names[0]
		}
		if i.SharedSize >= 0 {
			t.OwnBytes = known(i.Size - i.SharedSize)
		}
		t.UnusedForSeconds = c.Unused[t.key()]
		switch {
		case used[i.ID]:
			t.State, t.UnusedForSeconds = control.CleanupInUse, 0
		case stays[i.ID]:
			t.State = control.CleanupPrevious
		case late[i.ID] && t.UnusedForSeconds < newestLonger*limit:
			t.State = control.CleanupNewest
		case t.UnusedForSeconds >= limit:
			t.State = control.CleanupDue
		}
		out = append(out, t)
	}
	for _, one := range v.containers {
		if !unknown(one, l) {
			continue
		}
		t := thing{FoundThing: control.FoundThing{Kind: control.CleanupContainer, ID: one.ID, Name: one.ID, State: control.CleanupWaiting}}
		if len(one.Names) > 0 {
			t.Name = one.Names[0]
		}
		if t.UnusedForSeconds = c.Unused[t.key()]; t.UnusedForSeconds >= limit {
			t.State = control.CleanupDue
		}
		out = append(out, t)
	}
	attached := needed(v, l)
	for _, n := range v.networks {
		t := thing{FoundThing: control.FoundThing{Kind: control.CleanupNetwork, ID: n.ID, Name: n.Name, State: control.CleanupWaiting}}
		if attached[n.ID] || attached[n.Name] {
			t.State = control.CleanupInUse
		} else if t.UnusedForSeconds = c.Unused[t.key()]; t.UnusedForSeconds >= limit {
			t.State = control.CleanupDue
		}
		out = append(out, t)
	}
	return out
}

func known(bytes int64) *int64 {
	if bytes < 0 {
		return nil
	}
	return &bytes
}

// others counts the images that are not ours.
func others(images []engine.ListedImage, ours map[string]bool, registry string) *control.OtherImages {
	out := &control.OtherImages{}
	for _, i := range images {
		if ours[i.ID] {
			continue
		}
		total := &out.Foreign
		if names := i.Names(); len(names) > 0 && allBegin(names, registry) {
			total = &out.Mirrored
		}
		total.Count++
		total.SizeBytes += max(i.Size, 0)
	}
	return out
}

// found are the things for a report.
func found(things []thing) []control.FoundThing {
	out := []control.FoundThing{}
	for _, t := range things {
		one := t.FoundThing
		one.Name = cut(one.Name, control.MaxCleanupName)
		out = append(out, one)
	}
	if len(out) > control.MaxCleanupFound {
		own := func(t control.FoundThing) int64 {
			if t.OwnBytes == nil {
				return -1
			}
			return *t.OwnBytes
		}
		slices.SortFunc(out, func(a, b control.FoundThing) int {
			return cmp.Or(cmp.Compare(own(b), own(a)), strings.Compare(a.ID, b.ID))
		})
		out = out[:control.MaxCleanupFound]
	}
	slices.SortFunc(out, func(a, b control.FoundThing) int {
		return cmp.Or(strings.Compare(a.State, b.State), strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	return out
}

// cut leaves at most so many characters.
func cut(text string, most int) string {
	all := []rune(text)
	if len(all) <= most {
		return text
	}
	return string(all[:most-1]) + "…"
}
