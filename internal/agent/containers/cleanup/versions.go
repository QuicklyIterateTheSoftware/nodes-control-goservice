package cleanup

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// version is a tag like 2026.1227.92639: the year, the month and day, and the time, each a number without zeros before it. As text 92639 would come after 101205.
type version [3]string

var versions = regexp.MustCompile(`^0*([0-9]+)\.0*([0-9]+)\.0*([0-9]+)$`)

func parseVersion(tag string) (version, bool) {
	m := versions.FindStringSubmatch(tag)
	if m == nil {
		return version{}, false
	}
	return version(m[1:]), true
}

func (v version) compare(w version) int {
	return slices.CompareFunc(v[:], w[:], func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b)) // the longer number is the larger one
	})
}

// versionsOf are the highest version of these names in each of their repositories.
func versionsOf(names []reference) map[string]version {
	out := map[string]version{}
	for _, n := range names {
		v, ok := parseVersion(n.tag)
		if !ok {
			continue
		}
		if before, has := out[n.repository]; !has || v.compare(before) > 0 {
			out[n.repository] = v
		}
	}
	return out
}

func references(names []string) (all []reference) {
	for _, name := range names {
		all = append(all, refer(name))
	}
	return all
}

// highest are the ones for which nothing higher has come. Those that are equal cannot be ordered, so all of them are.
type highest[T any] struct {
	value T
	ids   map[string]bool
}

func (h *highest[T]) add(id string, value T, compare func(a, b T) int) {
	order := 1
	if h.ids != nil {
		order = compare(value, h.value)
	}
	if order > 0 {
		h.value, h.ids = value, map[string]bool{}
	}
	if order >= 0 {
		h.ids[id] = true
	}
}

// newest are the IDs of the newest images of each repository, of those that pass: the highest version, and of the images without a version there those that came last. Nobody knows which of the
// two kinds is newer.
func newest(images []engine.ListedImage, seen map[string]int64, pass func(engine.ListedImage) bool) map[string]map[string]bool {
	versioned, others := map[string]*highest[version]{}, map[string]*highest[int64]{}
	for _, i := range images {
		if !pass(i) {
			continue
		}
		has := versionsOf(references(i.Names()))
		for repository := range repositories(i.Names()) {
			if v, ok := has[repository]; ok {
				at(versioned, repository).add(i.ID, v, version.compare)
			} else {
				at(others, repository).add(i.ID, seen[i.ID], cmp.Compare[int64])
			}
		}
	}
	out := map[string]map[string]bool{}
	for repository, h := range versioned {
		out[repository] = h.ids
	}
	for repository, h := range others {
		if out[repository] == nil {
			out[repository] = map[string]bool{}
		}
		maps.Copy(out[repository], h.ids)
	}
	return out
}

func at[T any](all map[string]*highest[T], repository string) *highest[T] {
	if all[repository] == nil {
		all[repository] = &highest[T]{}
	}
	return all[repository]
}

// newestBelow are the IDs of the highest version below another one in a repository, of those that pass.
func newestBelow(images []engine.ListedImage, repository string, most version, pass func(engine.ListedImage) bool) map[string]bool {
	var h highest[version]
	for _, i := range images {
		if v, ok := versionsOf(references(i.Names()))[repository]; ok && v.compare(most) < 0 && pass(i) {
			h.add(i.ID, v, version.compare)
		}
	}
	return h.ids
}

// versionsInUse are the highest version in use of each repository. The names count by which an image is used, too: Swarm pulls by the digest, and the image has no tag then.
func versionsInUse(v view, l *control.WantedList, used map[string]bool) map[string]version {
	names := users(v, l)
	for _, i := range v.images {
		if used[i.ID] {
			names = append(names, references(i.Names())...)
		}
	}
	return versionsOf(names)
}
