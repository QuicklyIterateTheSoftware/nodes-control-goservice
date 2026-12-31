package server_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// becomes puts a definition and has the machine report what came of it.
func (m *machine) becomes(t *testing.T, id, outcome string, more, body map[string]any) service {
	t.Helper()
	status := 200
	if count(t, m.Env, "service") == 0 {
		status = 201
	}
	s := putService(t, m.Env, id, status, body)
	return m.decides(t, id, s.Generation, outcome, more)
}

func (m *machine) decides(t *testing.T, id string, generation int64, outcome string, more map[string]any) service {
	t.Helper()
	v := reportedService(id, "example", generation, "running", nil)
	v["result"] = outcomeOf(generation, outcome, more)
	m.says(t, v)
	return viewService(t, m.Env, id)
}

func withSecrets(token string) map[string]any {
	return map[string]any{"image": "example:" + token, "secrets": map[string]any{"TOKEN": token},
		"secretFiles": []any{map[string]any{"secret": "key-" + token, "path": "tls.key", "content": "content of " + token}}}
}

func versionOf(s service) string {
	if s.VersionBefore == nil {
		return ""
	}
	return s.VersionBefore.Deployment + " " + s.VersionBefore.Image
}

func TestTheVersionBeforeComesBack(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	path := "/" + id + "/rollback"
	first := definition("d1", withSecrets("one"))
	if s := alpha.becomes(t, id, "healthy", nil, first); versionOf(s) != "" {
		t.Errorf("%+v", s.VersionBefore)
	}
	refusedService(t, e, 409, "no-version-before", "POST", path, nil)
	refusedService(t, e, 404, "unknown-service", "POST", "/"+cid(2)+"/rollback", nil)
	refusedService(t, e, 400, "invalid-request", "POST", path, map[string]any{"deployment": strings.Repeat("x", 201)})

	second := definition("d2", withSecrets("two"))
	putService(t, e, id, 200, second)
	refusedService(t, e, 409, "update-running", "POST", path, nil)
	if w := alpha.only(t); !slices.Equal(w.KeepSecrets, []string{"key-one"}) {
		t.Errorf("the secrets of the version before are not kept: %q", w.KeepSecrets)
	}
	if s := alpha.decides(t, id, 2, "healthy", nil); versionOf(s) != "d1 example:one" {
		t.Errorf("%+v", s.VersionBefore)
	}

	for range 2 { // the same call again changes nothing
		s := callService(t, e, "POST", path, 200, map[string]any{"deployment": "back"})
		if s.Generation != 3 || s.Result.Operation != "deploy" || s.Result.ReturnsTo == nil || *s.Result.ReturnsTo != 1 || str(s.Result.Deployment) != "back" || str(s.Image) != "example:one" {
			t.Fatalf("%+v %+v", s, s.Result)
		}
	}
	w := alpha.only(t)
	if o := alpha.open(t, w); w.Operation != "deploy" || w.Definition["deployment"] != "d1" || o.Secrets["TOKEN"] != "one" || o.Files["key-one"] != "content of one" {
		t.Errorf("%+v %+v", w, o)
	}
	if s := alpha.decides(t, id, 3, "healthy", nil); versionOf(s) != "" || s.Result.Outcome != "healthy" {
		t.Errorf("%+v", s)
	}
	refusedService(t, e, 409, "no-version-before", "POST", path, nil)
	if n := count(t, e, "service_version_secret"); n != 0 {
		t.Errorf("%d secrets stay", n)
	}
	// Its definition is the first one again, also for whoever requests that.
	if s := putService(t, e, id, 200, first); s.Generation != 3 {
		t.Errorf("%+v", s)
	}
	second["deployment"] = "d2 again"
	if s := alpha.becomes(t, id, "healthy", nil, second); s.Generation != 4 || versionOf(s) != "d1 example:one" {
		t.Errorf("%+v", s)
	}
}

func TestWhichVersionIsTheOneBefore(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	volatile := func(deployment, image string) map[string]any {
		return definition(deployment, map[string]any{"image": image, "environment": map[string]any{"V": deployment}, "volatile": map[string]any{"environment": []any{"V"}}})
	}
	kept := map[string]any{"kept": true}
	for _, step := range []struct {
		what    string
		outcome string
		more    map[string]any
		body    map[string]any
		want    string
	}{
		{"the first", "healthy", nil, volatile("d1", "a"), ""},
		{"the same in other words", "healthy", kept, volatile("d2", "a"), ""},
		{"another", "healthy", nil, volatile("d3", "b"), "d2 a"},
		{"the same in other words", "healthy", kept, volatile("d4", "b2"), "d2 a"},
		{"one that fails", "failed", nil, volatile("d5", "c"), "d4 b2"},
		{"another that fails", "rolled-back", nil, volatile("d6", "d"), "d4 b2"},
		{"one that keeps the tasks, with another label", "healthy", kept, definition("d7", map[string]any{"image": "b3", "labels": map[string]any{"route": "x"}}), "d4 b2"},
	} {
		if s := alpha.becomes(t, id, step.outcome, step.more, step.body); versionOf(s) != step.want {
			t.Errorf("%s: the one before is %q, not %q", step.what, versionOf(s), step.want)
		}
	}
	if n := count(t, e, "service_version"); n != 1 {
		t.Errorf("%d versions stay", n)
	}
	// One that could not be put back can be tried again, and what is requested next has it before it still.
	callService(t, e, "POST", "/"+id+"/rollback", 200, nil)
	if s := alpha.decides(t, id, 8, "failed", nil); versionOf(s) != "d4 b2" {
		t.Errorf("%+v", s.VersionBefore)
	}
	if s := alpha.becomes(t, id, "healthy", nil, volatile("d9", "e")); versionOf(s) != "d4 b2" {
		t.Errorf("%+v", s.VersionBefore)
	}
}

func TestAServiceThatWasOnlyTakenOverHasNoVersionBefore(t *testing.T) {
	e, alpha := oneManager(t)
	alpha.swarm.unmanaged = []any{map[string]any{"name": "example", "application": "dev:example", "image": "a"}}
	alpha.report(t)
	id := cid(1)
	callService(t, e, "POST", "/"+id+"/takeover", 201, map[string]any{"consumer": "tests", "swarm": "alpha", "application": "dev:example"})
	refusedService(t, e, 409, "update-running", "POST", "/"+id+"/rollback", nil)
	alpha.decides(t, id, 1, "healthy", nil)
	refusedService(t, e, 409, "no-version-before", "POST", "/"+id+"/rollback", nil)
	alpha.becomes(t, id, "healthy", nil, definition("d1", nil))
	refusedService(t, e, 409, "no-version-before", "POST", "/"+id+"/rollback", nil)
}

func TestAPendingResultSaysThatTheTasksAreHealthy(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	putService(t, e, id, 201, definition("d1", nil))
	if s := alpha.decides(t, id, 1, "pending", nil); s.Result.HealthySince != nil || s.Result.ImageLocal != nil { // as an older agent does
		t.Errorf("%+v", s.Result)
	}
	at := e.Clock.Now().Add(-time.Minute).UTC()
	revision := workload(t, e)
	if s := alpha.decides(t, id, 1, "pending", map[string]any{"healthySince": at, "imageLocal": true}); s.Result.Outcome != "pending" || s.Result.HealthySince == nil ||
		!s.Result.HealthySince.Equal(at) || s.Result.ImageLocal == nil || !*s.Result.ImageLocal {
		t.Errorf("%+v", s.Result)
	}
	if workload(t, e) != revision {
		t.Error("the agents get a new list for it")
	}
	if s := alpha.decides(t, id, 1, "pending", map[string]any{"imageLocal": false}); s.Result.HealthySince != nil || *s.Result.ImageLocal {
		t.Errorf("one is not healthy any more: %+v", s.Result)
	}
	if s := alpha.decides(t, id, 1, "rolled-back", map[string]any{"healthySince": at}); s.Result.HealthySince != nil {
		t.Errorf("%+v", s.Result)
	}
	if s := alpha.becomes(t, id, "healthy", map[string]any{"healthySince": at}, definition("d2", nil)); s.Result.HealthySince == nil || s.Result.At == nil {
		t.Errorf("%+v", s.Result)
	}
}

func TestASecretThatIsThereNeedsNoContent(t *testing.T) {
	e, alpha := oneManager(t)
	files := map[string]any{"secretFiles": []any{map[string]any{"secret": "there", "path": "a"}, map[string]any{"secret": "new", "path": "b", "content": "c"}}}
	putService(t, e, cid(1), 201, definition("d1", files))
	w := alpha.only(t)
	defined := w.Definition["secretFiles"].([]any)
	if o := alpha.open(t, w); len(o.Files) != 1 || o.Files["new"] != "c" || defined[0].(map[string]any)["existing"] != true || defined[1].(map[string]any)["existing"] != nil {
		t.Errorf("%+v %+v", o, defined)
	}
	only := map[string]any{"secretFiles": []any{map[string]any{"secret": "there", "path": "a"}}}
	if s := putService(t, e, cid(1), 200, definition("d2", only)); s.Generation != 2 {
		t.Errorf("%+v", s)
	}
	if w := alpha.only(t); w.Sealed != nil {
		t.Error("there is nothing to seal")
	}
	refusedService(t, e, 400, "invalid-request", "PUT", "/"+cid(1), definition("d3", map[string]any{"secretFiles": []any{
		map[string]any{"secret": "there", "path": "a"}, map[string]any{"secret": "there", "path": "b", "content": "c"}}}))
}

type comparison struct {
	Swarm, Name          string
	Service, Problem     *string
	Found, ReplacesTasks *bool
	Changes              []struct {
		Field, Change string
		Name          *string
		ReplacesTasks bool
	}
	Problems []string
	Room     *struct {
		Free                bool
		Code, Message, Node *string
	}
}

type serviceQuestion struct {
	ID      string
	Service wantedService
}

// asks compares a definition while the machine answers.
func (m *machine) asks(t *testing.T, body map[string]any, answer func(serviceQuestion) map[string]any) (out comparison) {
	t.Helper()
	return m.asksAs(t, testkit.Admin, "", body, answer)
}

func (m *machine) asksAs(t *testing.T, caller, query string, body map[string]any, answer func(serviceQuestion) map[string]any) (out comparison) {
	t.Helper()
	tag := m.tag(t)
	done := make(chan []byte, 1)
	go func() {
		status, _, raw := m.Call(t, caller, "POST", servicesPath+"/comparison"+query, body)
		if status != 200 {
			t.Errorf("%d %s", status, raw)
		}
		done <- raw
	}()
	var list struct{ Comparisons []serviceQuestion }
	m.Must(t, "", "GET", wantedPath, nil, &list, m.headers(t, "If-None-Match", tag, "Prefer", "wait=50")...)
	if len(list.Comparisons) != 1 {
		t.Fatalf("%+v", list)
	}
	q := list.Comparisons[0]
	m.Must(t, "", "PUT", "/nodes/api/agent/service-comparisons/"+q.ID, answer(q), nil, m.headers(t)...)
	if err := json.Unmarshal(<-done, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWhatADefinitionWouldChange(t *testing.T) {
	e, alpha := oneManager(t)
	go e.Nodes.Watch(t.Context(), 10*time.Millisecond)
	path := servicesPath + "/comparison"
	body := definition("d2", withSecrets("sesame"))
	withVol := definition("d2", map[string]any{"volumes": []any{map[string]any{"name": "data", "path": "/data"}}})
	e.Refused(t, 400, "invalid-request", testkit.Admin, "POST", path, withVol)
	e.Refused(t, 409, "agent-too-old", testkit.Admin, "POST", path, body)
	alpha.swarm.abilities, alpha.swarm.names = []any{"compare", "compare", "x\n"}, []any{"data"}
	alpha.report(t)
	var swarms []struct{ Abilities []string }
	e.Must(t, "qits:agent", "GET", "/nodes/api/swarms", nil, &swarms)
	if !slices.Equal(swarms[0].Abilities, []string{"compare"}) {
		t.Errorf("%+v", swarms)
	}

	// One that is unknown here.
	nothing := map[string]any{"found": false, "changes": []any{}, "replacesTasks": false, "problems": []any{}, "problem": nil}
	stranger := ""
	c := alpha.asks(t, body, func(q serviceQuestion) map[string]any {
		stranger = q.Service.ID
		if o := alpha.open(t, q.Service); o.Secrets["TOKEN"] != "sesame" || o.Files["key-sesame"] == "" || q.Service.Definition["swarm"] != theSwarm ||
			len(q.Service.DataNodes) != 0 || q.Service.Operation != "deploy" {
			t.Errorf("%+v", q.Service)
		}
		return nothing
	})
	if c.Service != nil || c.Swarm != theSwarm || c.Name != "example" || c.Found == nil || *c.Found || *c.ReplacesTasks || c.Problem != nil {
		t.Errorf("%+v", c)
	}
	if stranger == "" || count(t, e, "service") != 0 || count(t, e, "service_question") != 0 || len(alpha.take(t).Services) != 0 {
		t.Error("something was changed")
	}

	// One that was requested.
	alpha.becomes(t, cid(1), "healthy", nil, definition("d1", nil))
	generation := viewService(t, e, cid(1)).Generation
	c = alpha.asks(t, body, func(q serviceQuestion) map[string]any {
		if q.Service.ID != cid(1) {
			t.Errorf("%+v", q.Service)
		}
		return map[string]any{"found": true, "replacesTasks": true, "problem": nil, "problems": []any{"the network\nis not there"},
			"changes": []any{map[string]any{"field": "secrets", "name": "TOKEN", "change": "added", "replacesTasks": true}}}
	})
	if str(c.Service) != cid(1) || !*c.Found || !*c.ReplacesTasks || len(c.Changes) != 1 || c.Changes[0].Field != "secrets" || str(c.Changes[0].Name) != "TOKEN" ||
		c.Changes[0].Change != "added" || !c.Changes[0].ReplacesTasks || !slices.Equal(c.Problems, []string{"the network is not there"}) {
		t.Errorf("%+v", c)
	}
	if s := viewService(t, e, cid(1)); s.Generation != generation || s.Result.Outcome != "healthy" {
		t.Errorf("it was changed: %+v", s)
	}

	// Without an answer that says something, nothing is claimed.
	c = alpha.asks(t, body, func(serviceQuestion) map[string]any {
		return map[string]any{"found": false, "changes": []any{}, "replacesTasks": false, "problems": []any{}, "problem": "Docker is away"}
	})
	if str(c.Problem) != "Docker is away" || c.Found != nil || c.ReplacesTasks != nil {
		t.Errorf("%+v", c)
	}

	e.Refused(t, 400, "invalid-request", testkit.Admin, "POST", path, definition("d2", map[string]any{"image": ""}))
	e.Refused(t, 404, "unknown-swarm", testkit.Admin, "POST", path, definition("d2", map[string]any{"swarm": "other"}))
	e.Refused(t, 404, "unknown-question", "", "PUT", "/nodes/api/agent/service-comparisons/"+cid(9), nothing, alpha.headers(t)...)
	bad := map[string]any{"found": true, "changes": []any{map[string]any{"field": "x", "name": nil, "replacesTasks": true}}, "replacesTasks": true, "problems": []any{}, "problem": nil}
	e.Refused(t, 400, "invalid-request", "", "PUT", "/nodes/api/agent/service-comparisons/"+cid(9), bad, alpha.headers(t)...)
	if status, _, _ := e.Call(t, "qits:agent", "POST", path, body); status != 403 {
		t.Errorf("a reader may ask: %d", status)
	}
	e.Nodes.LogWait = 30 * time.Millisecond
	e.Refused(t, 504, "no-answer", testkit.Admin, "POST", path, body)
	if count(t, e, "service_question") != 0 {
		t.Error("the question stays")
	}
	e.Clock.Add(2 * time.Minute)
	e.Refused(t, 503, "node-away", testkit.Admin, "POST", path, body)
}

func TestAQuestionWhoseTaskHasDiedGoes(t *testing.T) {
	e, alpha := oneManager(t)
	asked := `{"id":"` + cid(1) + `","generation":1,"operation":"deploy","wanted":"running","consumer":"a","dataNodes":[],"secretNames":[]}`
	for i := range 2 {
		e.Exec(t, "INSERT INTO service_question (id, node_id, service, asked_at) VALUES ($1, $2, $3, $4)", cid(70+i), testkit.ID(1), asked, e.Clock.Now())
	}
	var list struct{ Comparisons []serviceQuestion }
	e.Must(t, "", "GET", wantedPath, nil, &list, alpha.headers(t)...)
	if len(list.Comparisons) != 1 || list.Comparisons[0].ID != cid(70) {
		t.Errorf("not one at a time: %+v", list)
	}
	e.Clock.Add(2 * time.Minute)
	if err := e.Nodes.CleanUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := count(t, e, "service_question"); n != 0 {
		t.Errorf("%d stay", n)
	}
}
