package cleanup

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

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

// img was built on that day, and has names with a digest among those without.
func img(n int, names ...string) engine.ListedImage {
	i := engine.ListedImage{ID: id(n), Created: time.Unix(int64(n)*day, 0), Size: 100, SharedSize: 40}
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
	web := func(n int) engine.ListedImage { return img(n, fmt.Sprintf("%sweb:%d", own, n)) }
	three := []engine.ListedImage{web(1), web(2), web(3)}
	for name, c := range map[string]struct {
		v      view
		unused map[int]int64
		want   string // of the images in their order
	}{
		"before the time":              {view{images: three}, map[int]int64{1: day - 1, 2: day, 3: day}, "waiting due newest"},
		"seven times":                  {view{images: three}, map[int]int64{1: 0, 2: 0, 3: 7*day - 1}, "waiting waiting newest"},
		"the newest is due":            {view{images: three}, map[int]int64{1: 0, 2: 0, 3: 7 * day}, "waiting waiting due"},
		"a used one can be the newest": {view{images: three, containers: []engine.Container{{ImageID: id(3), Image: own + "web:3"}}}, map[int]int64{1: day, 2: day}, "due due in-use"},
		"a task keeps the one before":  {view{images: three, containers: []engine.Container{task(3, own+"web:3")}}, map[int]int64{1: 99 * day, 2: 99 * day}, "due previous in-use"},
		"also when an older one runs":  {view{images: three, containers: []engine.Container{task(1, own+"web:1")}}, map[int]int64{2: 99 * day, 3: 99 * day}, "in-use due previous"},
		"by the name of the image":     {view{images: three, containers: []engine.Container{task(3, id(3))}}, map[int]int64{1: 99 * day, 2: 99 * day}, "due previous in-use"},
		"a service of a manager":       {view{images: three, services: []string{own + "web:8@" + digest(8)}}, map[int]int64{1: 99 * day, 2: 99 * day, 3: 99 * day}, "due due previous"},
		"and what it had":              {view{images: three, services: []string{own + "web:3"}, before: []string{own + "web:1"}}, map[int]int64{2: 99 * day}, "previous previous in-use"},
		"used wins over what it had":   {view{images: three, services: []string{own + "web:3"}, before: []string{own + "web:3"}}, map[int]int64{1: 99 * day, 2: 99 * day}, "due previous in-use"},
		"a service of another one":     {view{images: three, services: []string{own + "api:1"}}, map[int]int64{1: day, 2: day, 3: 7 * day}, "due due due"},
		"each repository has a newest": {view{images: []engine.ListedImage{web(1), img(2, own+"api:1")}}, map[int]int64{1: day, 2: day}, "newest newest"},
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

func TestTheNewestOfTheSameSecond(t *testing.T) {
	a, b := img(1, own+"web:1"), img(2, own+"web:2")
	b.Created = a.Created
	for _, images := range [][]engine.ListedImage{{a, b}, {b, a}} {
		if got := newest(images, func(engine.ListedImage) bool { return true }); !reflect.DeepEqual(got, map[string]string{own + "web": id(2)}) {
			t.Errorf("%v", got)
		}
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
