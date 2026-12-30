package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func TestServiceLogsMultiNodeAndRedaction(t *testing.T) {
	w := newWorld(t)
	w.d.SetNode(enginetest.SwarmNode{ID: second, Hostname: "worker-1", Role: "worker", State: "ready", Availability: "active"})
	w.d.Publish("example:1", enginetest.Image{})

	secretVal := "super-secret-token-value-123"
	regPass := "registry-secret-pass-456"
	want := of(one, 1, "example:1")
	replicas := 2
	want.Replicas = &replicas
	want.Definition.Replicas = 2
	want.SecretNames = []string{"API_TOKEN"}
	want.Sealed = some("box")
	w.secrets[one] = containers.ServiceSecrets{
		Values: map[string]string{"API_TOKEN": secretVal},
		Login:  &containers.Login{Username: "puller", Password: regPass},
	}

	w.ask(want)
	w.until("two tasks running", func() bool {
		r := w.report(one)
		return r.ID == one && r.State == control.StateRunning && r.Running == 2
	})

	tasks := w.d.Tasks("dev-one")
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	w.d.LogTask(tasks[0].ID, "stdout", "manager started ok")
	w.d.LogTask(tasks[1].ID, "stderr", "worker saw "+secretVal+" and "+regPass)

	// All running tasks.
	ans := w.l.ServiceLogs(t.Context(), control.ServiceLogQuestion{ID: "q1", Service: one, Limit: 200})
	if ans.Problem != nil {
		t.Fatalf("unexpected problem: %s", *ans.Problem)
	}
	if len(ans.Tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(ans.Tasks))
	}
	if len(ans.Lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(ans.Lines))
	}
	if ans.Lines[0].Text != "manager started ok" || ans.Lines[0].Stream != "stdout" {
		t.Errorf("line 0 = %+v", ans.Lines[0])
	}
	if strings.Contains(ans.Lines[1].Text, secretVal) || strings.Contains(ans.Lines[1].Text, regPass) {
		t.Errorf("secret leaked in log line: %q", ans.Lines[1].Text)
	}
	if ans.Lines[1].Stream != "stderr" {
		t.Errorf("line 1 stream = %q, want stderr", ans.Lines[1].Stream)
	}

	// Specific task only.
	only := tasks[1].ID
	ansOne := w.l.ServiceLogs(t.Context(), control.ServiceLogQuestion{ID: "q2", Service: one, Task: &only, Limit: 10})
	if ansOne.Problem != nil || len(ansOne.Tasks) != 1 || ansOne.Tasks[0].ID != only || len(ansOne.Lines) != 1 {
		t.Fatalf("single task answer = %+v", ansOne)
	}

	// Unknown task ID -> problem.
	missing := "zzzzzzzzzzzzzzzzzzzzzzzzz"
	ansMissing := w.l.ServiceLogs(t.Context(), control.ServiceLogQuestion{ID: "q3", Service: one, Task: &missing, Limit: 10})
	if ansMissing.Problem == nil || *ansMissing.Problem != "no such task of this service" {
		t.Errorf("missing task = %+v", ansMissing)
	}

	// Unknown service -> problem.
	ansUnknown := w.l.ServiceLogs(t.Context(), control.ServiceLogQuestion{ID: "q4", Service: two, Limit: 10})
	if ansUnknown.Problem == nil || *ansUnknown.Problem != "the service is not in Docker" {
		t.Errorf("unknown service = %+v", ansUnknown)
	}
}

func TestServiceLogs501AndPartialFailureAndTruncation(t *testing.T) {
	w := newWorld(t)
	w.d.Publish("example:1", enginetest.Image{})
	secretVal := "secret-in-error-789"
	want := of(one, 1, "example:1")
	replicas := 2
	want.Replicas = &replicas
	want.Definition.Replicas = 2
	want.SecretNames = []string{"API_TOKEN"}
	want.Sealed = some("box")
	w.secrets[one] = containers.ServiceSecrets{Values: map[string]string{"API_TOKEN": secretVal}}

	w.ask(want)
	w.until("two tasks running", func() bool {
		r := w.report(one)
		return r.ID == one && r.State == control.StateRunning && r.Running == 2
	})

	tasks := w.d.Tasks("dev-one")
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	w.d.LogTask(tasks[0].ID, "stdout", strings.Repeat("a", maxServiceLogLine+500))

	// Make tasks[1] fail with HTTP 501 (unsupported log driver).
	w.d.Fail("GET", "/tasks/"+tasks[1].ID+"/logs", 501, "configured logging driver does not support reading")

	ans := w.l.ServiceLogs(t.Context(), control.ServiceLogQuestion{ID: "q5", Service: one, Limit: 200})
	if ans.Problem != nil {
		t.Fatalf("unexpected top-level problem: %s", *ans.Problem)
	}
	if len(ans.Lines) != 1 || len(ans.Lines[0].Text) != maxServiceLogLine {
		t.Fatalf("expected 1 truncated line of %d bytes, got %d lines", maxServiceLogLine, len(ans.Lines))
	}
	var got501 bool
	for _, tk := range ans.Tasks {
		if tk.ID == tasks[1].ID && tk.Problem != nil && strings.Contains(*tk.Problem, "Docker is set up to send them elsewhere") {
			got501 = true
		}
	}
	if !got501 {
		t.Errorf("expected 501 problem on task %s, got %+v", tasks[1].ID, ans.Tasks)
	}

	// Make tasks[1] return an error containing the secret; verify redaction in problem.
	w.d.Fail("GET", "/tasks/"+tasks[1].ID+"/logs", 500, "boom "+secretVal)
	ans2 := w.l.ServiceLogs(t.Context(), control.ServiceLogQuestion{ID: "q6", Service: one, Limit: 200})
	for _, tk := range ans2.Tasks {
		if tk.ID == tasks[1].ID {
			if tk.Problem == nil || strings.Contains(*tk.Problem, secretVal) {
				t.Errorf("problem not redacted or nil: %v", tk.Problem)
			}
		}
	}

	// Verify payload size capping keeps newest lines within MaxLogAnswer.
	big := strings.Repeat("b", 12000)
	lines := make([]string, 100)
	for i := range 100 {
		lines[i] = fmt.Sprintf("%03d:%s", i, big)
	}
	w.d.LogTask(tasks[0].ID, "stdout", lines...)
	ans3 := w.l.ServiceLogs(context.Background(), control.ServiceLogQuestion{ID: "q7", Service: one, Limit: 200})
	raw, _ := json.Marshal(ans3)
	if len(raw) > control.MaxLogAnswer {
		t.Errorf("encoded answer %d bytes exceeds MaxLogAnswer %d", len(raw), control.MaxLogAnswer)
	}
	if len(ans3.Lines) == 0 || !strings.HasPrefix(ans3.Lines[len(ans3.Lines)-1].Text, "099:") {
		t.Errorf("expected newest line 099 to be kept, got %d lines", len(ans3.Lines))
	}
}
