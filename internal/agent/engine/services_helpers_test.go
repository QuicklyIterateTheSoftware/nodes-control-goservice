package engine_test

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func TestWhatADocumentSays(t *testing.T) {
	spec := engine.ServiceSpec{Name: "x", Image: "app:1", Env: []string{"A=1"}, DNS: []string{"192.0.2.2", "192.0.2.1"}, Constraints: []string{"node.id==n"},
		Networks: []engine.ServiceNetwork{{Target: "net"}}, Secrets: []engine.ServiceSecret{{ID: "secret", Name: "s", File: "f"}}, Mounts: []engine.ServiceMount{{Type: "volume", Source: "v", Target: "/v"}}}
	d, err := spec.Document()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.DNS(), spec.DNS) || !slices.Equal(d.Constraints(), spec.Constraints) || !slices.Equal(d.NetworkIDs(), []string{"net"}) || !slices.Equal(d.SecretIDs(), []string{"secret"}) ||
		!d.HasMounts() || !slices.Equal(d.Environment(), spec.Env) {
		t.Error("something of it is not found")
	}
	task, err := engine.TemplateDocument(d.TaskTemplate())
	if err != nil || !slices.Equal(task.Environment(), spec.Env) {
		t.Errorf("%v", err)
	}
	spec.Constraints = nil
	other, _ := spec.Document()
	if engine.SameTemplate(d.TaskTemplate(), other.TaskTemplate(), engine.Ignoring{}) || !engine.SameTemplate(d.TaskTemplate(), other.TaskTemplate(), engine.Ignoring{Placement: true}) {
		t.Error("the placement")
	}
	if empty := engine.ServiceDocument(json.RawMessage(`{}`)); empty.HasMounts() || empty.DNS() != nil || empty.SecretIDs() != nil {
		t.Error("an empty one has something")
	}
}

func TestIsBadNetwork(t *testing.T) {
	for text, want := range map[string]bool{"dial tcp: lookup x: no such host": true, "received unexpected HTTP status: 503 Service Unavailable": true, "unexpected EOF": true,
		"manifest unknown": false, "unauthorized: authentication required": false, "no space left on device": false} {
		if engine.IsBadNetwork(errors.New(text)) != want {
			t.Error(text)
		}
	}
	if engine.IsBadNetwork(nil) {
		t.Error("nothing is wrong")
	}
}

func TestTheEventsOfServices(t *testing.T) {
	d := enginetest.New(t)
	d.SetSwarm("manager")
	d.Publish("app:1", enginetest.Image{})
	c := engine.New(d.Socket)
	stream, err := c.Events(t.Context(), engine.EventFilter{Types: []string{"service"}, Actions: []string{"create", "remove"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	doc, _ := engine.ServiceSpec{Name: "x", Image: "app:1", Replicas: 1}.Document()
	id, _, err := c.CreateService(t.Context(), doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveService(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"create", "remove"} {
		if e, err := stream.Next(); err != nil || e.Type != "service" || e.Action != action || e.ID != id || e.Attributes["name"] != "x" {
			t.Errorf("%v %+v", err, e)
		}
	}
}
