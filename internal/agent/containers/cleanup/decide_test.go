package cleanup

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	registry = "registry.qits.example.org/"
	own      = registry + "qits/"
	hour     = 3600
	day      = 24 * hour
)

func id(n int) string     { return fmt.Sprintf("sha256:%064x", 0xabc000+n) }
func digest(n int) string { return fmt.Sprintf("sha256:%064x", 0xdef000+n) }

// img has names with a digest among those without.
func img(n int, names ...string) engine.ListedImage {
	i := engine.ListedImage{ID: id(n), Size: 100, SharedSize: 40}
	for _, name := range names {
		if strings.Contains(name, "@") {
			i.RepoDigests = append(i.RepoDigests, name)
		} else {
			i.RepoTags = append(i.RepoTags, name)
		}
	}
	return i
}

func listOf(containers ...control.WantedContainer) *control.WantedList {
	return &control.WantedList{Containers: containers, Cleanup: &control.WantedCleanup{Remove: true, UnusedForSeconds: day, ImagePrefixes: []string{own}, RegistryPrefix: registry}}
}

func wanted(image, how string) control.WantedContainer {
	w := control.WantedContainer{ID: "wanted", Wanted: how}
	w.Spec.Image = image
	return w
}

func TestWhatIsOurs(t *testing.T) {
	before := map[string]bool{id(1): true}
	for name, c := range map[string]struct {
		image engine.ListedImage
		want  bool
	}{
		"a tag":                       {img(2, own+"web:1"), true},
		"two tags and a digest":       {img(2, own+"web:1", own+"web:2", own+"web@"+digest(1)), true},
		"only a digest":               {img(2, own+"web@"+digest(1)), true},
		"one foreign name":            {img(2, own+"web:1", "mine:1"), false},
		"a foreign digest":            {img(2, own+"web:1", "mine@"+digest(1)), false},
		"a third party's":             {img(2, registry+"hub/library/postgres:17"), false},
		"another registry":            {img(2, "evil.example/"+own+"web:1"), false},
		"no name, and ours before":    {img(1), true},
		"no name, and never ours":     {img(2), false},
		"another name now":            {img(1, "mine:1"), false},
		"a project with a longer one": {img(2, registry+"qits-other/web:1"), false},
	} {
		if got := marked([]engine.ListedImage{c.image}, []string{own}, before)[c.image.ID]; got != c.want {
			t.Errorf("%s: %t", name, got)
		}
	}
	if len(marked([]engine.ListedImage{img(1, "x:1")}, []string{""}, nil)) != 0 {
		t.Error("an empty prefix is no prefix")
	}
}

func TestWhatIsInUse(t *testing.T) {
	image := img(1, own+"web:1", own+"web@"+digest(1))
	hub := img(2, "postgres:17")
	for name, c := range map[string]struct {
		image        engine.ListedImage
		v            view
		list         []control.WantedContainer
		used, before bool
	}{
		"nothing":                     {image: image},
		"a container by its image":    {image: image, v: view{containers: []engine.Container{{ImageID: id(1), Image: "x"}}}, used: true},
		"a container by the name":     {image: image, v: view{containers: []engine.Container{{ImageID: id(9), Image: own + "web:1"}}}, used: true},
		"a short ID":                  {image: image, v: view{containers: []engine.Container{{ImageID: id(9), Image: id(1)[7:19]}}}, used: true},
		"another container":           {image: image, v: view{containers: []engine.Container{{ImageID: id(9), Image: own + "web:2"}}}},
		"wanted":                      {image: image, list: []control.WantedContainer{wanted(own+"web:1", control.WantedStopped)}, used: true},
		"wanted by its ID":            {image: image, list: []control.WantedContainer{wanted(id(1), control.WantedRunning)}, used: true},
		"wanted with tag and digest":  {image: image, list: []control.WantedContainer{wanted(own+"web:7@"+digest(1), control.WantedRunning)}, used: true},
		"the tag has another digest":  {image: image, list: []control.WantedContainer{wanted(own+"web:1@"+digest(8), control.WantedRunning)}, used: true},
		"ended":                       {image: image, list: []control.WantedContainer{wanted(own+"web:1", control.WantedEnded)}},
		"a service":                   {image: image, v: view{services: []string{own + "web:1@" + digest(1)}}, used: true},
		"the digest is the ID":        {image: image, v: view{services: []string{own + "web:7@" + id(1)}}, used: true},
		"what a service had":          {image: image, v: view{before: []string{own + "web@" + digest(1)}}, before: true},
		"a service without an image":  {image: image, v: view{services: []string{""}, before: []string{""}}},
		"the long name of Docker Hub": {image: hub, list: []control.WantedContainer{wanted("docker.io/library/postgres:17", control.WantedRunning)}, used: true},
		"without a tag":               {image: img(3, "postgres:latest"), list: []control.WantedContainer{wanted("postgres", control.WantedRunning)}, used: true},
		"no name at all":              {image: image, list: []control.WantedContainer{wanted("??", control.WantedRunning)}},
	} {
		c.v.images = []engine.ListedImage{c.image}
		used, before := inUse(c.v, listOf(c.list...))
		if used[c.image.ID] != c.used || before[c.image.ID] != c.before {
			t.Errorf("%s: %t %t", name, used[c.image.ID], before[c.image.ID])
		}
	}
}

func TestWhichContainersAreUnknown(t *testing.T) {
	ours := map[string]string{labelID: "a"}
	list := listOf(control.WantedContainer{ID: "b", Wanted: control.WantedEnded})
	list.Removals = []control.Removal{{Kind: control.RemoveContainer, ID: "c"}, {Kind: control.RemoveVolume, ID: "a"}}
	for name, c := range map[string]struct {
		c    engine.Container
		want bool
	}{
		"exited":          {engine.Container{State: "exited", Labels: ours}, true},
		"created":         {engine.Container{State: "created", Labels: ours}, true},
		"dead":            {engine.Container{State: "dead", Labels: ours}, true},
		"running":         {engine.Container{State: "running", Labels: ours}, false},
		"paused":          {engine.Container{State: "paused", Labels: ours}, false},
		"restarting":      {engine.Container{State: "restarting", Labels: ours}, false},
		"removing":        {engine.Container{State: "removing", Labels: ours}, false},
		"a person's":      {engine.Container{State: "exited"}, false},
		"of a task":       {engine.Container{State: "exited", Labels: map[string]string{labelID: "a", engine.LabelTaskID: ""}}, false},
		"wanted ended":    {engine.Container{State: "exited", Labels: map[string]string{labelID: "b"}}, false},
		"to be removed":   {engine.Container{State: "exited", Labels: map[string]string{labelID: "c"}}, false},
		"no id at all is": {engine.Container{State: "exited", Labels: map[string]string{labelID: ""}}, true},
	} {
		if got := unknown(c.c, list); got != c.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

func TestTheStates(t *testing.T) {
	task := func(n int, image string) engine.Container {
		return engine.Container{ID: "task", State: "running", ImageID: id(n), Image: image, Labels: map[string]string{engine.LabelTaskID: "t"}}
	}
	web := func(n int) engine.ListedImage { return img(n, fmt.Sprintf("%sweb:1.0.%d", own, n)) }
	three := []engine.ListedImage{web(1), web(2), web(3)}
	for name, c := range map[string]struct {
		v      view
		unused map[int]int64
		want   string // of the images in their order
	}{
		"before the time":              {view{images: three}, map[int]int64{1: day - 1, 2: day, 3: day}, "waiting due newest"},
		"seven times":                  {view{images: three}, map[int]int64{1: 0, 2: 0, 3: 7*day - 1}, "waiting waiting newest"},
		"the newest is due":            {view{images: three}, map[int]int64{1: 0, 2: 0, 3: 7 * day}, "waiting waiting due"},
		"a used one can be the newest": {view{images: three, containers: []engine.Container{{ImageID: id(3), Image: own + "web:1.0.3"}}}, map[int]int64{1: day, 2: day}, "due due in-use"},
		"a task keeps the one before":  {view{images: three, containers: []engine.Container{task(3, own+"web:1.0.3")}}, map[int]int64{1: 99 * day, 2: 99 * day}, "due previous in-use"},
		"also when an older one runs":  {view{images: three, containers: []engine.Container{task(1, own+"web:1.0.1")}}, map[int]int64{2: 99 * day, 3: 99 * day}, "in-use due previous"},
		"by the name of the image":     {view{images: three, containers: []engine.Container{task(3, id(3))}}, map[int]int64{1: 99 * day, 2: 99 * day}, "due previous in-use"},
		"a service of a manager":       {view{images: three, services: []string{own + "web:1.0.8@" + digest(8)}}, map[int]int64{1: 99 * day, 2: 99 * day, 3: 99 * day}, "due due previous"},
		"and what it had":              {view{images: three, services: []string{own + "web:1.0.3"}, before: []string{own + "web:1.0.1"}}, map[int]int64{2: 99 * day}, "previous previous in-use"},
		"used wins over what it had":   {view{images: three, services: []string{own + "web:1.0.3"}, before: []string{own + "web:1.0.3"}}, map[int]int64{1: 99 * day, 2: 99 * day}, "due previous in-use"},
		"a service of another one":     {view{images: three, services: []string{own + "api:1.0.1"}}, map[int]int64{1: day, 2: day, 3: 7 * day}, "due due due"},
		"each repository has a newest": {view{images: []engine.ListedImage{web(1), img(2, own+"api:1.0.1")}}, map[int]int64{1: day, 2: day}, "newest newest"},
		"without a name":               {view{images: []engine.ListedImage{img(1), web(2)}}, map[int]int64{1: day, 2: day}, "due newest"},
	} {
		n := counters{Ours: map[string]bool{}, Unused: map[string]int64{}}
		for _, i := range c.v.images {
			n.Ours[i.ID] = true
		}
		for i, seconds := range c.unused {
			n.Unused[key(control.CleanupImage, id(i))] = seconds
		}
		var got []string
		for _, one := range judge(c.v, listOf(), n) {
			got = append(got, one.State)
			if one.State == control.CleanupInUse && one.UnusedForSeconds != 0 {
				t.Errorf("%s: in use, and unused for %d s", name, one.UnusedForSeconds)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// with are counters of images that are all ours, with the numbers by which they came.
func with(images []engine.ListedImage, seen map[int]int64) counters {
	c := counters{Ours: map[string]bool{}, Unused: map[string]int64{}, Seen: map[string]int64{}}
	for _, i := range images {
		c.Ours[i.ID] = true
		c.Seen[i.ID] = 1
	}
	for n, number := range seen {
		c.Seen[id(n)] = number
	}
	return c
}

// The smallest ID is on the newest image wherever there is an order, so that the order of the IDs would be wrong.
func TestTheNewest(t *testing.T) {
	const workspace, mirror = own + "workspace", own + "qits-mirror-node"
	for name, c := range map[string]struct {
		images []engine.ListedImage
		seen   map[int]int64
		want   map[string][]int
	}{
		"the time of the day has no zero before it": {[]engine.ListedImage{img(4, workspace+":2026.1227.53917"), img(1, workspace+":2026.1227.101205"), img(2, workspace+":2026.1227.92047"), img(3, workspace+":2026.1227.80157")},
			nil, map[string][]int{workspace: {1}}},
		"two of a day": {[]engine.ListedImage{img(2, mirror+":2026.1227.32744"), img(1, mirror+":2026.1227.92639")}, nil, map[string][]int{mirror: {1}}},
		"two days":     {[]engine.ListedImage{img(2, mirror+":2026.1002.173231"), img(1, mirror+":2026.1222.172900")}, nil, map[string][]int{mirror: {1}}},
		"two months":   {[]engine.ListedImage{img(2, mirror+":2026.927.235959"), img(1, mirror+":2026.1002.7")}, nil, map[string][]int{mirror: {1}}},
		"two years":    {[]engine.ListedImage{img(2, mirror+":2026.1231.235959"), img(1, mirror+":2027.101.0")}, nil, map[string][]int{mirror: {1}}},
		"more than 64 bits": {[]engine.ListedImage{img(2, mirror+":1.0.99999999999999999998"), img(1, mirror+":1.0.99999999999999999999"), img(3, mirror+":1.0.9")},
			nil, map[string][]int{mirror: {1}}},
		"the version counts, not when it came": {[]engine.ListedImage{img(2, mirror+":2026.1226.1"), img(1, mirror+":2026.1227.1")}, map[int]int64{2: 9}, map[string][]int{mirror: {1}}},
		"the highest of several tags": {[]engine.ListedImage{img(2, mirror+":2026.1227.5"), img(1, mirror+":2026.1227.10", mirror+":2026.1226.7", mirror+":latest", mirror+"@"+digest(1))},
			nil, map[string][]int{mirror: {1}}},
		"unversioned, of one look":   {[]engine.ListedImage{img(1, mirror+"@"+digest(1)), img(2, mirror+":latest")}, nil, map[string][]int{mirror: {1, 2}}},
		"unversioned, one came last": {[]engine.ListedImage{img(1, mirror+"@"+digest(1)), img(2, mirror+"@"+digest(2)), img(3, mirror+"@"+digest(3))}, map[int]int64{1: 2}, map[string][]int{mirror: {1}}},
		"no versions": {[]engine.ListedImage{img(1, mirror+":v2026.1227.1"), img(2, mirror+":2026.1227"), img(3, mirror+":2026.1227.1-rc"), img(4, mirror+":2026.1227.1.1")},
			nil, map[string][]int{mirror: {1, 2, 3, 4}}},
		"both kinds": {[]engine.ListedImage{img(4, mirror+":2026.1226.1"), img(3, mirror+":2026.1227.1"), img(2, mirror+"@"+digest(2)), img(1, mirror+":latest")},
			map[int]int64{1: 3, 4: 9}, map[string][]int{mirror: {1, 3}}},
		"several repositories on one image": {[]engine.ListedImage{img(1, workspace+":2026.1227.9", mirror+":2026.1201.1"), img(2, workspace+":2026.1227.8"), img(3, mirror+":2026.1202.1")},
			nil, map[string][]int{workspace: {1}, mirror: {3}}},
		"a version in another repository does not count": {[]engine.ListedImage{img(1, workspace+":2026.1227.9", mirror+":latest"), img(2, mirror+"@"+digest(2))}, map[int]int64{2: 5},
			map[string][]int{workspace: {1}, mirror: {2}}},
	} {
		want := map[string]map[string]bool{}
		for repository, ids := range c.want {
			want[repository] = map[string]bool{}
			for _, n := range ids {
				want[repository][id(n)] = true
			}
		}
		backwards := slices.Clone(c.images)
		slices.Reverse(backwards)
		for _, images := range [][]engine.ListedImage{c.images, backwards} {
			if got := newest(images, with(images, c.seen).Seen, func(engine.ListedImage) bool { return true }); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %v, want %v", name, got, want)
			}
		}
	}
}

func TestTheWayBack(t *testing.T) {
	const web = own + "web"
	v := func(n int) string { return fmt.Sprintf("%s:2026.1227.%d", web, n) }
	// The IDs run against the versions.
	image := func(n int) engine.ListedImage { return img(1_000_000-n, v(n)) }
	four := []engine.ListedImage{image(80157), image(92047), image(101205), image(110000)}
	task := func(imageID, name string) engine.Container {
		return engine.Container{ID: "task", State: "running", ImageID: imageID, Image: name, Labels: map[string]string{engine.LabelTaskID: "t"}}
	}
	for name, c := range map[string]struct {
		v    view
		seen map[int]int64
		want string // of the images in their order, all unused for a very long time
	}{
		"the newest runs":                      {view{images: four, containers: []engine.Container{task(four[3].ID, v(110000))}}, nil, "due due previous in-use"},
		"a newer one is there":                 {view{images: four, containers: []engine.Container{task(four[2].ID, v(101205))}}, nil, "due previous in-use previous"},
		"two newer ones":                       {view{images: four, containers: []engine.Container{task(four[1].ID, v(92047))}}, nil, "previous in-use due previous"},
		"two run":                              {view{images: four, containers: []engine.Container{task(four[0].ID, v(80157)), task(four[2].ID, v(101205))}}, nil, "in-use previous in-use previous"},
		"the oldest runs":                      {view{images: four, containers: []engine.Container{task(four[0].ID, v(80157))}}, nil, "in-use due due previous"},
		"no service has it":                    {view{images: four, containers: []engine.Container{{ID: "x", ImageID: four[2].ID, Image: v(101205)}}}, nil, "due due in-use due"},
		"what a service had stays too":         {view{images: four, services: []string{v(110000)}, before: []string{v(80157)}}, nil, "previous due previous in-use"},
		"a service of a version elsewhere":     {view{images: four, services: []string{v(100000)}}, nil, "due previous due previous"},
		"Swarm pulled it by the digest":        {view{images: []engine.ListedImage{four[0], four[1], img(7, web+"@"+digest(7)), four[3]}, containers: []engine.Container{task(id(7), v(101205)+"@"+digest(7))}}, nil, "due previous in-use previous"},
		"those before it have only digests":    {view{images: []engine.ListedImage{img(9, web+"@"+digest(9)), img(8, web+"@"+digest(8)), img(7, web+"@"+digest(7))}, containers: []engine.Container{task(id(7), v(7)+"@"+digest(7))}}, map[int]int64{9: 1, 8: 2, 7: 3}, "due previous in-use"},
		"nobody knows which of the two is it":  {view{images: []engine.ListedImage{img(9, web+"@"+digest(9)), img(8, web+"@"+digest(8)), img(7, web+"@"+digest(7))}, containers: []engine.Container{task(id(7), v(7)+"@"+digest(7))}}, nil, "previous previous in-use"},
		"one with a version, one without":      {view{images: []engine.ListedImage{four[0], four[1], img(8, web+":latest"), four[3]}, containers: []engine.Container{task(four[3].ID, v(110000))}}, nil, "due previous previous in-use"},
		"the running version of another image": {view{images: append([]engine.ListedImage{img(5, own+"api:2026.1227.1")}, four...), containers: []engine.Container{task(four[3].ID, v(110000))}}, nil, "due due due previous in-use"},
	} {
		n := with(c.v.images, c.seen)
		for _, i := range c.v.images {
			n.Unused[key(control.CleanupImage, i.ID)] = 99 * day
		}
		if got := states(judge(c.v, listOf(), n)); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func states(things []thing) string {
	var all []string
	for _, one := range things {
		all = append(all, one.State)
	}
	return strings.Join(all, " ")
}

func TestTheNumbers(t *testing.T) {
	a, b, c, d := img(4, own+"web:latest"), img(3, "mine:1"), img(2, own+"web@"+digest(2)), img(1, own+"web@"+digest(1))
	see := func(before counters, images ...engine.ListedImage) counters {
		return before.after(view{images: images}, listOf(), 600, true)
	}
	first := see(counters{}, a, b)
	if want := map[string]int64{id(4): 1, id(3): 1}; !reflect.DeepEqual(first.Seen, want) {
		t.Errorf("%v", first.Seen)
	}
	second := see(first, a, b, c, d)
	if want := map[string]int64{id(4): 1, id(3): 1, id(2): 2, id(1): 2}; !reflect.DeepEqual(second.Seen, want) {
		t.Errorf("%v", second.Seen)
	}
	third := see(second, b, d)
	if want := map[string]int64{id(3): 1, id(1): 2}; !reflect.DeepEqual(third.Seen, want) {
		t.Errorf("a number goes with its image: %v", third.Seen)
	}
	if again := see(third, a, b, d); again.Seen[id(4)] != 3 {
		t.Errorf("one that comes back is new: %v", again.Seen)
	}
}

func TestTheCounters(t *testing.T) {
	image, box := key(control.CleanupImage, id(1)), key(control.CleanupContainer, "box")
	free := view{images: []engine.ListedImage{img(1, own+"web:1")}, containers: []engine.Container{{ID: "box", State: "exited", ImageID: id(9), Labels: map[string]string{labelID: "a"}}}}
	c := counters{}.after(free, listOf(), 600, true)
	if c.Unused[image] != 0 || c.Unused[box] != 0 || len(c.Unused) != 2 {
		t.Errorf("what is new begins at 0: %v", c.Unused)
	}
	c = c.after(free, listOf(), 600, true).after(free, listOf(), 500, false)
	if c.Unused[image] != 1100 || c.Unused[box] != 600 {
		t.Errorf("%v", c.Unused)
	}
	if n := c.after(free, listOf(control.WantedContainer{ID: "a", Wanted: control.WantedStopped}), 600, false); len(n.Unused) != 1 {
		t.Errorf("a container that is wanted again: %v", n.Unused)
	}
	busy := free
	busy.services = []string{own + "web:1"}
	if n := c.after(busy, listOf(), 600, true); n.Unused[image] != 0 || n.after(free, listOf(), 600, true).Unused[image] != 0 {
		t.Errorf("used once: %v", n.Unused)
	}
	if n := c.after(view{}, listOf(), 600, true); len(n.Unused)+len(n.Ours) != 0 {
		t.Errorf("what is gone: %v", n)
	}
	if c.Unused[image] != 1100 {
		t.Error("the counters of before were changed")
	}
}

func TestWhatIsFound(t *testing.T) {
	var things []thing
	for i := range control.MaxCleanupFound + 5 {
		bytes := int64(i)
		things = append(things, thing{FoundThing: control.FoundThing{ID: fmt.Sprintf("%05d", i), Name: "n", State: []string{"waiting", "due"}[i%2], OwnBytes: &bytes}})
	}
	things[1004].OwnBytes = nil
	got := found(things)
	if len(got) != control.MaxCleanupFound || got[0].State != "due" || got[0].ID != "00005" || got[999].ID != "01002" {
		t.Errorf("%d: %+v %+v", len(got), got[0], got[len(got)-1])
	}
}

func TestTheOthers(t *testing.T) {
	images := []engine.ListedImage{img(1, own+"web:1"), img(2, registry+"hub/library/postgres:17"), img(3, registry+"quay/x:1", "mine:1"), img(4, "secret-project:1"), img(5), img(6, own+"web:1", registry+"hub/x:1")}
	ours := map[string]bool{id(1): true}
	if got := others(images, ours, registry); *got != (control.OtherImages{Mirrored: control.ImageTotal{Count: 2, SizeBytes: 200}, Foreign: control.ImageTotal{Count: 3, SizeBytes: 300}}) {
		t.Errorf("%+v", got)
	}
	if got := others(images, ours, ""); got.Mirrored.Count != 0 || got.Foreign.Count != 5 {
		t.Errorf("%+v", got)
	}
}
