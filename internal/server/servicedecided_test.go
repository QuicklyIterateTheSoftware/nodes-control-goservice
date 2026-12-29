package server_test

import (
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
