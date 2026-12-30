package server_test

import (
	"strings"
	"testing"
)

// other is the definition of a deployment in other words, as a caller makes it that builds it from what it finds.
func other(deployment string) map[string]any {
	return definition(deployment, map[string]any{"image": "example@sha256:1", "replicas": 2, "environment": map[string]any{"A": "2"}, "secrets": map[string]any{"TOKEN": "t"}})
}

func TestADecidedDeploymentIsNotTriedAgain(t *testing.T) {
	for _, outcome := range []string{"rolled-back", "failed", "healthy"} {
		t.Run(outcome, func(t *testing.T) {
			e, alpha := oneManager(t)
			id := cid(1)
			alpha.becomes(t, id, "healthy", nil, definition("d1", nil))
			second := func(commit string) map[string]any { // as seen in a trial: only what is volatile differed
				return definition("d2", map[string]any{"image": "example:2", "environment": map[string]any{"COMMIT": commit}, "volatile": map[string]any{"environment": []any{"COMMIT"}}})
			}
			alpha.becomes(t, id, outcome, nil, second("one"))
			before, revision := alpha.only(t), workload(t, e)
			for _, body := range []map[string]any{second("two"), other("d2")} {
				s := putService(t, e, id, 200, body)
				if s.Generation != 2 || s.Result.Outcome != outcome || str(s.Result.Deployment) != "d2" || str(s.Image) != "example:2" || *s.Replicas != 1 || workload(t, e) != revision {
					t.Fatalf("%+v %+v", s, s.Result)
				}
			}
			if w := alpha.only(t); w.Generation != before.Generation || !w.Settled || w.Sealed != nil || w.Definition["image"] != "example:2" {
				t.Errorf("%+v", w)
			}
			// The same version on purpose.
			if s := putService(t, e, id, 200, definition("d3", map[string]any{"image": "example:2"})); s.Generation != 3 || s.Result.Outcome != "pending" {
				t.Fatalf("%+v", s)
			}
			// Neither while another one is under way, nor after it.
			for _, now := range []string{"pending", "healthy"} {
				alpha.says(t, reportedService(id, "example", 3, "running", now))
				if s := putService(t, e, id, 200, other("d2")); s.Generation != 3 || s.Result.Outcome != now || str(s.Result.Deployment) != "d3" {
					t.Errorf("%s: %+v %+v", now, s, s.Result)
				}
				if r := resultsOf(t, e, id, "?deployment=d2"); len(r) != 1 || r[0].Outcome != outcome || r[0].Generation != 2 {
					t.Errorf("%+v", r)
				}
			}
		})
	}
}

func TestASupersededDeploymentIsNotTriedAgain(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	putService(t, e, id, 201, definition("d1", nil))
	if s := putService(t, e, id, 200, other("d1")); s.Generation != 2 {
		t.Fatalf("one that is not decided is another request: %+v", s)
	}
	putService(t, e, id, 200, definition("d2", nil))
	if s := putService(t, e, id, 200, definition("d1", nil)); s.Generation != 3 || str(s.Result.Deployment) != "d2" {
		t.Errorf("%+v", s)
	}
	alpha.says(t, reportedService(id, "example", 3, "running", "healthy"))
	if s := putService(t, e, id, 200, definition("d1", nil)); s.Generation != 3 {
		t.Errorf("%+v", s)
	}
}

// qits-deployments puts the resolver back so: the last good deployment, by its own name.
func TestAHealthyDeploymentComesBackOverAFailedOne(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	alpha.becomes(t, id, "healthy", nil, definition("d1", nil))
	alpha.becomes(t, id, "failed", nil, definition("d2", map[string]any{"image": "example:2"}))
	if s := putService(t, e, id, 200, definition("d1", nil)); s.Generation != 3 || str(s.Result.Deployment) != "d1" || str(s.Image) != "example:1" {
		t.Fatalf("%+v", s)
	}
	alpha.decides(t, id, 3, "failed", nil)
	if s := putService(t, e, id, 200, other("d1")); s.Generation != 3 || s.Result.Outcome != "failed" {
		t.Errorf("it is tried once: %+v", s)
	}
}

// "back" is a rollback in these histories, any other word a deployment.
func TestOnlyTheLastHealthyDeploymentComesBack(t *testing.T) {
	image := func(deployment string) map[string]any {
		return definition(deployment, map[string]any{"image": "example:" + deployment})
	}
	for _, c := range []struct {
		history        string
		taken, refused []string
	}{
		{"d1 healthy, d2 healthy, d3 failed", []string{"d2"}, []string{"d1", "d3"}},
		{"d1 healthy, d2 healthy, d3 failed, d4 failed", []string{"d2"}, []string{"d1", "d3", "d4"}},
		{"d1 healthy, d2 healthy, d3 failed, d2 failed", nil, []string{"d1", "d2", "d3"}},
		{"d1 healthy, d2 failed, back healthy, d3 failed", []string{"d1"}, []string{"d2", "d3"}},
		{"d1 healthy, d2 healthy, back healthy, d3 failed", []string{"d1", "d2"}, []string{"d3"}},
		{"d1 healthy, d2 healthy, back failed", []string{"d2"}, []string{"d1"}},
		{"d1 healthy, d2 healthy, back healthy, d3 healthy, back healthy, d4 failed", []string{"d1", "d3"}, []string{"d2", "d4"}}, // the second one goes back to the first
		{"d1 healthy, d2 healthy, d3 failed, d2 superseded, d4 failed", []string{"d2"}, []string{"d1", "d3", "d4"}},
		{"d1 healthy, d2 healthy, d3 failed, d2 superseded, d4 superseded, d5 failed", []string{"d2"}, []string{"d1", "d3", "d4", "d5"}},
		{"d1 healthy, d2 healthy, d3 failed, d2 superseded, d4 failed, d2 failed", nil, []string{"d1", "d2", "d3", "d4"}},
		{"d1 healthy, d2 failed, back healthy, d3 failed, d1 superseded, d4 failed", []string{"d1"}, []string{"d2", "d3", "d4"}},
		{"d1 healthy, d2 superseded, d3 failed", []string{"d1"}, []string{"d2", "d3"}},
		{"d1 healthy, d2 healthy, d3 failed, d2 superseded, d4 rolled-back", nil, []string{"d1", "d2", "d3", "d4"}},
		{"d1 healthy, d2 healthy, d3 pending", nil, []string{"d1", "d2"}},
		{"d1 healthy, d2 healthy, d3 healthy", nil, []string{"d1", "d2", "d3"}},
		{"d1 healthy, d2 healthy, d3 rolled-back", nil, []string{"d1", "d2", "d3"}},
	} {
		for i := range max(1, len(c.taken)) { // one that is taken changes the history, so each has its own
			name := c.history
			if len(c.taken) > 0 {
				name += ", then " + c.taken[i]
			}
			t.Run(name, func(t *testing.T) {
				e, alpha := oneManager(t)
				id := cid(1)
				outcomes := map[string]string{}
				var before service
				for _, step := range strings.Split(c.history, ", ") {
					word, outcome, _ := strings.Cut(step, " ")
					if word == "back" {
						s := callService(t, e, "POST", "/"+id+"/rollback", 200, nil)
						before = alpha.decides(t, id, s.Generation, outcome, nil)
						continue
					}
					generation := before.Generation
					if outcome == "superseded" { // no agent begins it, so the next step overtakes it
						before = putService(t, e, id, 200, image(word))
					} else {
						before = alpha.becomes(t, id, outcome, nil, image(word))
					}
					if before.Generation != generation+1 {
						t.Fatalf("%s: %+v", step, before)
					}
					outcomes[word] = outcome
				}
				revision := workload(t, e)
				for _, d := range c.refused {
					s := putService(t, e, id, 200, other(d))
					if s.Generation != before.Generation || s.Result.Outcome != before.Result.Outcome || str(s.Image) != str(before.Image) || workload(t, e) != revision {
						t.Fatalf("%s is taken: %+v %+v", d, s, s.Result)
					}
					if w := alpha.only(t); w.Generation != before.Generation || w.Definition["image"] != str(before.Image) {
						t.Errorf("%s: %+v", d, w)
					}
					if r := resultsOf(t, e, id, "?deployment="+d); len(r) == 0 || r[0].Outcome != outcomes[d] {
						t.Errorf("%s: %+v", d, r)
					}
				}
				if len(c.taken) == 0 {
					return
				}
				d := c.taken[i]
				if s := putService(t, e, id, 200, image(d)); s.Generation != before.Generation+1 || str(s.Result.Deployment) != d || s.Result.Outcome != "pending" || str(s.Image) != "example:"+d {
					t.Errorf("%s is not taken: %+v %+v", d, s, s.Result)
				}
			})
		}
	}
}

func TestOnlyADefinitionDecidesADeployment(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	path := "/" + id
	alpha.becomes(t, id, "healthy", nil, definition("d1", nil))
	generation := int64(1)
	for _, call := range []struct {
		method, path string
		body         map[string]any
	}{
		{"POST", "/restart", map[string]any{"deployment": "word"}},
		{"PUT", "/replicas", map[string]any{"replicas": 2, "deployment": "word"}},
		{"POST", "/restart", nil},
	} {
		generation++
		if s := callService(t, e, call.method, path+call.path, 200, call.body); s.Generation != generation {
			t.Fatalf("%s: %+v", call.path, s)
		}
		alpha.decides(t, id, generation, "healthy", nil)
	}
	alpha.becomes(t, id, "healthy", nil, definition("d2", map[string]any{"image": "example:2"}))
	if s := callService(t, e, "POST", path+"/rollback", 200, map[string]any{"deployment": "word"}); s.Generation != 6 || str(s.Image) != "example:1" {
		t.Fatalf("%+v", s)
	}
	alpha.decides(t, id, 6, "healthy", nil)
	if s := putService(t, e, id, 200, definition("word", nil)); s.Generation != 7 {
		t.Errorf("%+v", s)
	}
}
