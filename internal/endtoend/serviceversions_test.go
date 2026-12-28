package endtoend

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

type compared struct {
	Service, Problem     *string
	Found, ReplacesTasks *bool
	Changes              []struct {
		Field, Change string
		Name          *string
		ReplacesTasks bool
	}
	Problems []string
}

// compares asks what a definition would change, which never changes anything and never shows a value.
func (w *world) compares(alpha *node, body map[string]any) (c compared) {
	w.t.Helper()
	since := len(alpha.d.Calls())
	var answer json.RawMessage
	w.ask(200, "POST", servicesPath+"/comparison", body, &answer)
	raw := string(answer)
	if err := json.Unmarshal(answer, &c); err != nil {
		w.t.Fatal(err)
	}
	if n := alpha.updates(since); n != 0 || strings.Contains(raw, password) || strings.Contains(raw, content) || strings.Contains(raw, token) {
		w.t.Fatalf("%d updates, %s", n, raw)
	}
	if c.Problem != nil || c.Found == nil || c.ReplacesTasks == nil {
		w.t.Fatalf("no comparison: %s", raw)
	}
	return c
}

func (c compared) fields() (all []string) {
	for _, one := range c.Changes {
		if !strings.HasPrefix(one.Field, "docker.") { // how tasks are replaced, which no request says in full
			all = append(all, one.Field+" "+text(one.Name))
		}
	}
	return all
}

// A service that somebody else started is compared, taken over and defined as it is. Its task is the same from the beginning to the end.
func TestATakeoverAndADefinitionReplaceNoTask(t *testing.T) {
	w, alpha := swarm(t)
	alpha.foreignService(web, map[string]string{application: "env:web"})
	w.until("it can be taken over", func() bool { return slices.Equal(w.unmanaged(), []string{web}) })
	tasks := alpha.running(web)
	body := definition(web, "app:1", "d1", map[string]any{"labels": map[string]any{application: "env:web"}, "secrets": map[string]any{"PASSWORD": password}})
	delete(body, "memoryMb")
	if c := w.compares(alpha, body); c.Service != nil || !*c.Found || *c.ReplacesTasks || len(c.fields()) != 0 {
		t.Errorf("%q %+v", c.fields(), c)
	}
	w.ask(201, "POST", servicesPath+"/"+one+"/takeover", map[string]any{"consumer": "tests", "swarm": "alpha", "application": "env:web"}, nil)
	w.becomes(one, "healthy", 1)
	if c := w.compares(alpha, body); text(c.Service) != one || *c.ReplacesTasks {
		t.Errorf("%+v", c)
	}
	other := maps.Clone(body)
	other["memoryMb"], other["secrets"] = 128, map[string]any{"PASSWORD": password + "2"}
	if c := w.compares(alpha, other); !*c.ReplacesTasks || !slices.Equal(c.fields(), []string{"secrets PASSWORD", "memoryMb null"}) && !slices.Equal(c.fields(), []string{"memoryMb null", "secrets PASSWORD"}) {
		t.Errorf("%q %+v", c.fields(), c)
	}
	w.deploy(200, one, body)
	if s := w.becomes(one, "healthy", 2); !s.Result.Kept || s.Result.HealthySince == nil || s.Result.ImageLocal == nil {
		t.Errorf("%+v", s.Result)
	}
	if now := alpha.running(web); !slices.Equal(now, tasks) || alpha.d.TasksStarted(web) != 1 {
		t.Errorf("it was %q and is %q", tasks, now)
	}
}

func TestTheVersionBeforeRunsAgain(t *testing.T) {
	w, alpha := swarm(t)
	first := definition(web, "app:1", "d1", map[string]any{"secrets": map[string]any{"TOKEN": token},
		"secretFiles": []any{map[string]any{"secret": "key-1", "path": "tls.key", "content": content}}})
	w.runs(one, first)
	w.deploy(200, one, definition(web, "app:2", "d2"))
	w.becomes(one, "healthy", 2)
	alpha.looksAgain(3, 6*time.Minute)
	if _, ok := alpha.d.SecretData("key-1"); !ok {
		t.Error("the secret of the version before is gone")
	}
	alpha.d.FailPull("app:1", "unauthorized: authentication required") // the registry does not give it, and the image is here

	var s deployed
	w.ask(200, "POST", servicesPath+"/"+one+"/rollback", map[string]any{"deployment": "back"}, &s)
	if s.Generation != 3 {
		t.Fatalf("%+v", s)
	}
	s = w.becomes(one, "healthy", 3)
	if now := alpha.docker(web); now.Image != "app:1" || !strings.Contains(string(now.Spec), "TOKEN="+token) || !strings.Contains(string(now.Spec), "key-1") || text(s.Image) != "app:1" ||
		s.Result.ReturnsTo == nil || *s.Result.ReturnsTo != 1 || !*s.Result.ImageLocal {
		t.Errorf("%+v %+v", s.Result, now)
	}
	w.ask(409, "POST", servicesPath+"/"+one+"/rollback", nil, nil)
	w.deploy(200, one, first)
	if s := w.service(one); s.Generation != 3 {
		t.Errorf("it has that definition: %+v", s)
	}
}

func TestHealthyBeforeSwarmHasWatchedItForLongEnough(t *testing.T) {
	w, alpha := swarm(t)
	w.runs(one, definition(web, "app:1", "d1"))
	release := alpha.d.HoldMonitor(web)
	defer release()
	w.deploy(200, one, definition(web, "app:2", "d2"))
	w.until("its tasks are healthy, and the result is open", func() bool {
		s := w.service(one)
		return s.Result.Generation == 2 && s.Result.HealthySince != nil && s.Result.Outcome == "pending"
	})
	release()
	if s := w.becomes(one, "healthy", 2); s.Result.HealthySince == nil {
		t.Errorf("%+v", s.Result)
	}
}
