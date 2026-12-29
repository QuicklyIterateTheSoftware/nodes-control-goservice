package server_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const cleanupsPath = "/nodes/api/cleanups"

type removal struct {
	ID, Kind, Name string
	At             time.Time
	FreedBytes     *int64
	Problem        *string
}

type thingFound struct {
	Kind, ID, Name, State string
	SizeBytes, OwnBytes   *int64
	UnusedForSeconds      int64
}

type total struct{ Count, SizeBytes int64 }

type nodeCleanup struct {
	Node                            struct{ ID, Target string }
	LookedAt, LastRemovedAt         *time.Time
	DueCount, Removed, Failed       int
	DueBytes, KeptBytes, FreedBytes int64
	Others                          *struct{ Mirrored, Foreign total }
}

type cleanupDetails struct {
	Remove           bool
	UnusedForSeconds int64
	nodeCleanup
	Found    []thingFound
	Removals []removal
}

func cleanupPath(target string) string { return "/nodes/api/nodes/" + target + "/cleanup" }

// cleanupOf reads both calls, which have to say the same.
func cleanupOf(t *testing.T, e *testkit.Env, target string) (out cleanupDetails) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", cleanupPath(target), nil, &out)
	if out.Found == nil || out.Removals == nil {
		t.Error("found or removals is null")
	}
	var all struct {
		Remove           bool
		UnusedForSeconds int64
		Nodes            []nodeCleanup
	}
	e.Must(t, "qits:agent", "GET", cleanupsPath, nil, &all)
	i := slices.IndexFunc(all.Nodes, func(n nodeCleanup) bool { return n.Node.Target == target })
	if i < 0 || !reflect.DeepEqual(all.Nodes[i], out.nodeCleanup) || all.Remove != out.Remove || all.UnusedForSeconds != out.UnusedForSeconds {
		t.Errorf("the list has %+v, and the node is %+v", all, out)
	}
	return out
}

func rid(n int) string { return fmt.Sprintf("0f000000-0000-4000-8000-%012d", n) }

func removed(n int, at time.Time, freed, problem any) map[string]any {
	return map[string]any{"id": rid(n), "kind": "image", "name": fmt.Sprint("registry.qits.example.org/qits/a:", n), "at": at, "freedBytes": freed, "problem": problem}
}

func foundImage(n int, state string, size, own any) map[string]any {
	return map[string]any{"kind": "image", "id": fmt.Sprint("sha256:", n), "name": fmt.Sprint("registry.qits.example.org/qits/a:", n), "sizeBytes": size, "ownBytes": own,
		"state": state, "unusedForSeconds": 600}
}

func (m *machine) cleans(t *testing.T, more map[string]any) {
	t.Helper()
	m.cleanup = cleaned(m.Clock.Now(), more)
	m.report(t)
}

func cleaned(at time.Time, more map[string]any) map[string]any {
	out := map[string]any{"lookedAt": at, "found": []any{}, "others": map[string]any{"mirrored": map[string]any{"count": 0, "sizeBytes": 0}, "foreign": map[string]any{"count": 0, "sizeBytes": 0}}, "removals": []any{}}
	maps.Copy(out, more)
	return out
}

func TestWhatIsUnusedOnTheNodes(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	for _, target := range []string{"alpha", "beta"} { // from an agent of before, and of none
		if c := cleanupOf(t, e, target); c.Remove || c.UnusedForSeconds != 86400 || c.LookedAt != nil || c.Others != nil || c.Removed != 0 || c.LastRemovedAt != nil || len(c.Found) != 0 {
			t.Errorf("%+v", c)
		}
	}
	now := e.Clock.Now()
	alpha.cleans(t, map[string]any{
		"found": []any{foundImage(1, "due", 100, 10), foundImage(2, "due", 100, nil), foundImage(3, "in-use", 100, 1), foundImage(4, "newest", nil, 2), foundImage(5, "previous", 100, 4),
			map[string]any{"kind": "container", "id": "c1", "name": "nodes-1", "sizeBytes": 8, "ownBytes": 8, "state": "waiting", "unusedForSeconds": 1}},
		"others":   map[string]any{"mirrored": map[string]any{"count": 2, "sizeBytes": 20}, "foreign": map[string]any{"count": 3, "sizeBytes": 30}},
		"removals": []any{removed(3, now, 5, nil), removed(2, now.Add(-time.Minute), nil, nil), removed(1, now.Add(-time.Hour), nil, "image is\nreferenced")},
	})
	c := cleanupOf(t, e, "alpha")
	if !c.LookedAt.Equal(now) || c.DueCount != 2 || c.DueBytes != 10 || c.KeptBytes != 15 || c.Others.Mirrored != (total{2, 20}) || c.Others.Foreign != (total{3, 30}) ||
		c.Removed != 2 || c.FreedBytes != 5 || c.Failed != 1 || !c.LastRemovedAt.Equal(now) {
		t.Errorf("%+v", c)
	}
	if len(c.Found) != 6 || c.Found[0].ID != "sha256:1" || c.Found[5].Kind != "container" || c.Found[3].SizeBytes != nil || c.Found[0].UnusedForSeconds != 600 {
		t.Errorf("%+v", c.Found)
	}
	if len(c.Removals) != 3 || c.Removals[0].ID != rid(3) || c.Removals[1].FreedBytes != nil || str(c.Removals[2].Problem) != "image is referenced" {
		t.Errorf("%+v", c.Removals)
	}
	if c := cleanupOf(t, e, "beta"); c.LookedAt != nil || c.Removed != 0 || len(c.Removals) != 0 {
		t.Errorf("of another node: %+v", c)
	}

	// It is taken over also while Docker is silent.
	e.Clock.Add(10 * time.Minute)
	docker := alpha.docker
	alpha.docker = nil
	alpha.cleans(t, map[string]any{"removals": []any{removed(4, e.Clock.Now(), 7, nil)}})
	if c := cleanupOf(t, e, "alpha"); !c.LookedAt.Equal(e.Clock.Now()) || c.Removed != 3 || c.FreedBytes != 12 || len(c.Found) != 0 || c.DueCount != 0 || len(c.Removals) != 4 {
		t.Errorf("without Docker: %+v", c)
	}
	alpha.docker = docker
	alpha.cleans(t, map[string]any{"lookedAt": nil, "others": nil})
	if c := cleanupOf(t, e, "alpha"); c.LookedAt != nil || c.Others != nil || c.Removed != 3 {
		t.Errorf("notes that were begun anew: %+v", c)
	}

	// What was removed stays as history with an agent from before, and when the node is removed.
	alpha.cleans(t, nil)
	alpha.cleanup = nil
	alpha.report(t)
	if c := cleanupOf(t, e, "alpha"); c.LookedAt != nil || c.Others != nil || c.Removed != 3 {
		t.Errorf("an agent from before: %+v", c)
	}
	alpha.cleans(t, nil)
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	if c := cleanupOf(t, e, "alpha"); c.LookedAt != nil || c.Others != nil || c.Removed != 3 {
		t.Errorf("a removed node: %+v", c)
	}
}

// written is what identifies the last write of each row of the cleanup.
func written(t *testing.T, e *testkit.Env) (out string) {
	t.Helper()
	if err := e.Pool.QueryRow(t.Context(), `SELECT concat((SELECT string_agg(xmin::text, ' ') FROM node_cleanup), ' | ',
		(SELECT string_agg(id::text || ' ' || xmin::text, ' ' ORDER BY id) FROM cleanup_removal), ' | ',
		(SELECT string_agg(id::text || ' ' || xmin::text, ' ' ORDER BY id) FROM cleanup_network_removal))`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnUnchangedCleanupIsNotWrittenAgain(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	now := e.Clock.Now()
	alpha.cleans(t, map[string]any{"found": []any{foundImage(1, "due", 100, 10)}, "removals": []any{removed(2, now, 5, nil), removed(1, now, nil, "in use")}})
	first, before := written(t, e), cleanupOf(t, e, "alpha")
	e.Quiet(t)
	alpha.report(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)} // the rest of the report is another one
	alpha.report(t)
	if again := written(t, e); again != first {
		t.Errorf("%s was written again: %s", first, again)
	}
	if c := cleanupOf(t, e, "alpha"); !reflect.DeepEqual(c, before) {
		t.Errorf("%+v, want %+v", c, before)
	}

	// Only the failure that is removed now changes. Its id is the same.
	e.Clock.Add(10 * time.Minute)
	alpha.cleanup.(map[string]any)["removals"] = []any{removed(1, e.Clock.Now(), 9, nil), removed(2, now, 5, nil)}
	alpha.report(t)
	c := cleanupOf(t, e, "alpha")
	if c.Failed != 0 || c.Removed != 2 || c.FreedBytes != 14 || !c.LastRemovedAt.Equal(e.Clock.Now()) || len(c.Removals) != 2 || c.Removals[0].ID != rid(1) || c.Removals[0].Problem != nil {
		t.Errorf("%+v", c)
	}
	row := func(all string) string { return all[strings.Index(all, rid(2)):] }
	if again := written(t, e); row(again) != row(first) || again == first {
		t.Errorf("%s, and before %s", again, first)
	}
	if got := rest(t, e, time.Hour); len(got) != 0 {
		t.Errorf("it was told: %v", got)
	}
}

func TestOldRemovalsGo(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	const days = 24 * time.Hour
	now := e.Clock.Now()
	alpha.cleans(t, map[string]any{"removals": []any{
		removed(5, now.Add(time.Hour), 1, nil), // noted while the clock was wrong
		removed(4, now, 1, nil), removed(3, now.Add(-30*days), 1, nil), removed(2, now.Add(-30*days-time.Second), 1, nil),
		removed(1, time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), 1, nil),
	}})
	if c := cleanupOf(t, e, "alpha"); len(c.Removals) != 2 || c.Removals[0].ID != rid(4) || c.Removals[1].ID != rid(3) || c.Removed != 2 {
		t.Errorf("%+v", c.Removals)
	}
	e.Clock.Add(time.Second)
	if c := cleanupOf(t, e, "alpha"); len(c.Removals) != 1 || c.Removed != 1 || count(t, e, "cleanup_removal") != 2 {
		t.Errorf("before the row is deleted: %+v", c)
	}
	cleanUp(t, e)
	if n := count(t, e, "cleanup_removal"); n != 1 {
		t.Errorf("%d are stored", n)
	}
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	if n := count(t, e, "cleanup_removal"); n != 1 {
		t.Errorf("%d are stored: the report has brought one back", n)
	}
	e.Clock.Add(30 * days)
	cleanUp(t, e)
	if c := cleanupOf(t, e, "alpha"); c.Removed != 0 || c.LastRemovedAt != nil || c.LookedAt == nil || count(t, e, "cleanup_removal") != 0 {
		t.Errorf("%+v", c)
	}
}

func TestAReportOfAWrongCleanup(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	now := e.Clock.Now()
	many := func(n int, one func(int) map[string]any) (out []any) {
		for i := range n {
			out = append(out, one(i))
		}
		return out
	}
	removal := func(key string, value any) map[string]any {
		r := removed(1, now, 1, nil)
		r[key] = value
		return map[string]any{"removals": []any{r}}
	}
	thing := func(key string, value any) map[string]any {
		f := foundImage(1, "due", 1, 1)
		f[key] = value
		return map[string]any{"found": []any{f}}
	}
	removals := func(i int) map[string]any { return removed(i, now, 1, nil) }
	images := func(i int) map[string]any { return foundImage(i, "waiting", 1, 1) }
	none := map[string]any{"count": 0, "sizeBytes": 0}
	for what, more := range map[string]map[string]any{
		"201 removals":     {"removals": many(201, removals)},
		"1001 things":      {"found": many(1001, images)},
		"a removal twice":  {"removals": []any{removals(1), removals(1)}},
		"a thing twice":    {"found": []any{images(1), images(1)}},
		"negative others":  {"others": map[string]any{"mirrored": none, "foreign": map[string]any{"count": 0, "sizeBytes": -1}}},
		"no UUID":          removal("id", "1"),
		"no kind":          removal("kind", nil),
		"a volume":         removal("kind", "volume"),
		"negative bytes":   removal("freedBytes", -1),
		"no time":          removal("at", "yesterday"),
		"another kind":     thing("kind", "volume"),
		"another state":    thing("state", "old"),
		"no id":            thing("id", " "),
		"a negative size":  thing("sizeBytes", -1),
		"negative own":     thing("ownBytes", -1),
		"negative seconds": thing("unusedForSeconds", -1),
	} {
		t.Run(what, func(t *testing.T) {
			alpha.cleanup = cleaned(now, more)
			e.Refused(t, 400, "invalid-request", "", "PUT", wantedPath, alpha.body(), alpha.headers(t)...)
		})
	}
	if n := count(t, e, "node_cleanup") + count(t, e, "cleanup_removal"); n != 0 {
		t.Errorf("%d rows of refused reports", n)
	}

	alpha.cleans(t, map[string]any{"removals": many(200, removals), "found": many(1000, images)})
	if c := cleanupOf(t, e, "alpha"); c.Removed != 200 || len(c.Found) != 1000 {
		t.Errorf("%d removals and %d things", c.Removed, len(c.Found))
	}

	// Texts are made fit, a failure stays one, and what nobody here knows is ignored.
	e.Exec(t, "DELETE FROM cleanup_removal")
	long := removed(1, now, 5, "a\n"+strings.Repeat("x", 2000))
	long["name"] = strings.Repeat("n", 600)
	long["later"] = "unknown"
	alpha.cleans(t, map[string]any{"later": 1, "found": nil, "removals": []any{long, removed(2, now, 5, " ")}, "lookedAt": "0001-01-01T00:00:00Z"})
	c := cleanupOf(t, e, "alpha")
	if c.LookedAt != nil || c.Failed != 2 || c.Removed != 0 || c.FreedBytes != 0 || len(c.Removals) != 2 || len(c.Removals[0].Name) != 512 || len(*c.Removals[0].Problem) != 1000 ||
		c.Removals[0].FreedBytes != nil || str(c.Removals[1].Problem) == "" {
		t.Errorf("%+v", c)
	}
}

func TestWhoReadsTheCleanups(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	for _, path := range []string{cleanupsPath, cleanupPath("alpha"), cleanupPath(testkit.ID(1))} {
		for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:desk", "qits:agent"} {
			e.Must(t, role, "GET", path, nil, nil)
		}
		if status, _, _ := e.Call(t, "qits:stranger", "GET", path, nil); status != http.StatusForbidden {
			t.Errorf("%s: %d for a stranger", path, status)
		}
		if status, _, _ := e.Call(t, "", "GET", path, nil); status != http.StatusUnauthorized {
			t.Errorf("%s: %d without a sign-in", path, status)
		}
	}
	e.Refused(t, 404, "unknown-node", testkit.Admin, "GET", cleanupPath("omega"), nil)
}

// A change of the settings reaches an agent with its next call, although the revision of its list is the same.
func TestTheSettingsOfTheCleanupReachTheAgents(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	type list struct {
		Revision   int64
		Containers []struct{ Generation int64 }
		Cleanup    struct {
			Remove           bool
			UnusedForSeconds int64
			ImagePrefixes    []string
			RegistryPrefix   string
		}
	}
	read := func(url, tag string) (status int, _ string, out list) {
		t.Helper()
		at := &testkit.Env{URL: url, Idp: e.Idp}
		status, header, raw := at.Call(t, "", "GET", wantedPath, nil, alpha.headers(t, "If-None-Match", tag)...)
		if status == http.StatusOK {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
		}
		return status, header.Get("ETag"), out
	}
	_, tag, before := read(e.URL, `"none"`)
	if c := before.Cleanup; c.Remove || c.UnusedForSeconds != 86400 || strings.Join(c.ImagePrefixes, " ") != "registry.qits.example.org/qits/" || c.RegistryPrefix != "registry.qits.example.org/" {
		t.Errorf("%+v", c)
	}
	if status, _, _ := read(e.URL, tag); status != http.StatusNotModified {
		t.Errorf("the same settings: %d", status)
	}
	restarted := e.Serve(t, nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random,
		Log: e.Nodes.Log, Announce: e.Nodes.Announce, Changed: e.Nodes.Changed, RemoveUnused: true, UnusedImagesFor: time.Hour}), nil)
	status, other, after := read(restarted, tag)
	if status != http.StatusOK || other == tag || !after.Cleanup.Remove || after.Cleanup.UnusedForSeconds != 3600 {
		t.Errorf("%d %s %+v", status, other, after)
	}
	if after.Revision != before.Revision || len(after.Containers) != 1 || after.Containers[0] != before.Containers[0] {
		t.Errorf("%+v, and before %+v", after, before)
	}
	if status, _, _ := read(restarted, other); status != http.StatusNotModified {
		t.Errorf("again: %d", status)
	}
	var all struct {
		Remove           bool
		UnusedForSeconds int64
	}
	(&testkit.Env{URL: restarted, Idp: e.Idp}).Must(t, testkit.Admin, "GET", cleanupsPath, nil, &all)
	if !all.Remove || all.UnusedForSeconds != 3600 {
		t.Errorf("%+v", all)
	}
}
