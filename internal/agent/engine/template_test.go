package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSameTemplate(t *testing.T) {
	const base = `{"ContainerSpec":{"Image":"a:1","Env":["A=1","B=2","A=3"],"Command":["x","y"],"Labels":{"l":"1"},
		"Mounts":[{"Type":"volume","Source":"v","Target":"/v"},{"Type":"bind","Source":"/b","Target":"/b"}],"Secrets":[{"SecretID":"s1","SecretName":"one","File":{"Name":"f","UID":"0","GID":"0","Mode":288}}],
		"DNSConfig":{"Nameservers":["1.1.1.1","2.2.2.2"]}},"Networks":[{"Target":"n1","Aliases":["a","b"]},{"Target":"n2"}],"Placement":{"Constraints":["node.id==x"]},"Resources":{"Limits":{"MemoryBytes":9007199254740993}}}`
	change := func(old, new string) string {
		if !strings.Contains(base, old) {
			t.Fatalf("no %s", old)
		}
		return strings.Replace(base, old, new, 1)
	}
	same := map[string]string{
		"itself":           base,
		"what Docker adds": change(`{"ContainerSpec":{`, `{"Runtime":"container","ForceUpdate":0,"LogDriver":null,"RestartPolicy":{"Condition":"any","MaxAttempts":0,"Delay":5000000000},"ContainerSpec":{"Isolation":"default","Hosts":[],"Healthcheck":{},"TTY":false,"StopGracePeriod":10000000000,`),
		"variables":        change(`"A=1","B=2","A=3"`, `"B=2","A=1","A=3"`),
		"networks":         change(`{"Target":"n1","Aliases":["a","b"]},{"Target":"n2"}`, `{"Target":"n2","Aliases":null},{"Target":"n1","Aliases":["b","a"]}`),
		"mounts":           change(`{"Type":"volume","Source":"v","Target":"/v"},{"Type":"bind","Source":"/b","Target":"/b"}`, `{"Source":"/b","Target":"/b","BindOptions":{"Propagation":"rprivate"}},{"Target":"/v","Type":"volume","Source":"v","ReadOnly":false,"VolumeOptions":{}}`),
		"a constraint":     change(`node.id==x`, `node.id == x`),
	}
	different := map[string]string{
		"the last value of a variable": change(`"A=1","B=2","A=3"`, `"A=3","B=2","A=1"`), "a command": change(`"x","y"`, `"y","x"`), "an image": change("a:1", "a:2"),
		"a number that a float cannot tell": change("9007199254740993", "9007199254740992"), "DNS": change(`"1.1.1.1","2.2.2.2"`, `"2.2.2.2","1.1.1.1"`), "a name for an ID": change(`"n1"`, `"net"`),
		"a network less": change(`,{"Target":"n2"}`, ""), "a force": change(`{"ContainerSpec"`, `{"ForceUpdate":1,"ContainerSpec"`), "read-only": change(`"Target":"/v"`, `"Target":"/v","ReadOnly":true`),
		"what nobody knows": change(`"Labels"`, `"Later":0,"Labels"`), "an init that is off": change(`"Labels"`, `"Init":false,"Labels"`), "a restart policy": change(`{"ContainerSpec"`, `{"RestartPolicy":{"Condition":"none"},"ContainerSpec"`),
		"a constraint": change("node.id==x", "node.id!=x"), "a label": change(`"l":"1"`, `"l":""`), "no JSON": "{", "two documents": base + "{}", "nothing": "",
	}
	for want, list := range map[bool]map[string]string{true: same, false: different} {
		for name, other := range list {
			if got := SameTemplate(json.RawMessage(base), json.RawMessage(other), Ignoring{}); got != want || SameTemplate(json.RawMessage(other), json.RawMessage(base), Ignoring{}) != want {
				t.Errorf("%s: same is %v", name, got)
			}
		}
	}
	volatile := change(`"B=2"`, `"B=9","C=1"`)
	volatile = strings.Replace(strings.Replace(volatile, `"l":"1"`, `"l":"2","m":"3"`, 1), "a:1", "a@sha256:00", 1)
	if !SameTemplate(json.RawMessage(base), json.RawMessage(volatile), Ignoring{Env: []string{"B", "C"}, ContainerLabels: []string{"l", "m"}, Image: true}) ||
		SameTemplate(json.RawMessage(base), json.RawMessage(volatile), Ignoring{Env: []string{"B"}, ContainerLabels: []string{"l", "m"}, Image: true}) {
		t.Error("volatile values")
	}
	// Without labels at all is the same as when all of them are left out.
	if !SameTemplate(json.RawMessage(`{"ContainerSpec":{"Labels":{"l":"1"}}}`), json.RawMessage(`{"ContainerSpec":{}}`), Ignoring{ContainerLabels: []string{"l"}}) {
		t.Error("a label that does not count, and none")
	}

	port := func(endpoint string) ServiceDocument {
		return ServiceDocument(fmt.Sprintf(`{"Name":"x","TaskTemplate":%s%s}`, base, endpoint))
	}
	if !SameTasks(port(""), port(`,"EndpointSpec":{"Mode":"vip"}`), Ignoring{}) || SameTasks(port(""), port(`,"EndpointSpec":{"Ports":[{"TargetPort":1}]}`), Ignoring{}) ||
		!SameTasks(port(`,"EndpointSpec":{"Ports":[{"TargetPort":1,"PublishedPort":2,"Protocol":"tcp","PublishMode":"ingress"}]}`), port(`,"EndpointSpec":{"Mode":"vip","Ports":[{"TargetPort":1,"PublishedPort":2}]}`), Ignoring{}) {
		t.Error("the ports")
	}
}

func TestServiceDocument(t *testing.T) {
	const raw = `{"Name":"a","Labels":{"x":"1"},"Later":{"Big":12345678901234567890, "F":1.50},"TaskTemplate":{"ForceUpdate":3,"Odd":[1.0,null]},"Mode":{"Replicated":{"Replicas":2,"New":true}}}`
	d := ServiceDocument(raw)
	d, err1 := d.WithLabels(map[string]string{"y": "2"})
	d, err2 := d.WithReplicas(0)
	d, err3 := d.WithForceUpdate(4)
	if err1 != nil || err2 != nil || err3 != nil {
		t.Fatal(err1, err2, err3)
	}
	n, ok := d.Replicas()
	if d.Name() != "a" || len(d.Labels()) != 1 || d.Labels()["y"] != "2" || n != 0 || !ok || d.ForceUpdate() != 4 {
		t.Errorf("%s", string(d))
	}
	for _, kept := range []string{`12345678901234567890`, `1.50`, `[1.0,null]`, `"New":true`} {
		if !strings.Contains(string(d), kept) {
			t.Errorf("%s is lost: %s", kept, string(d))
		}
	}
	if fmt.Sprintf("%v %+v %#v %s", d, d, d, d) != "*** *** *** ***" {
		t.Errorf("it shows itself: %v", d)
	}
	if _, err := ServiceDocument(`{"Mode":{"Global":{}}}`).WithReplicas(1); err == nil {
		t.Error("a global service was scaled")
	}
	if n, ok := ServiceDocument(`{"Mode":{"Replicated":{}}}`).Replicas(); n != 1 || !ok {
		t.Error("without a number it is one")
	}
	if d, err := ServiceDocument(`{}`).WithForceUpdate(1); err != nil || d.ForceUpdate() != 1 {
		t.Errorf("%s %v", string(d), err)
	}
}

func TestClassifyPull(t *testing.T) {
	for message, want := range map[string]PullFailure{
		"manifest for a:1 not found: manifest unknown": PullImageMissing, "repository does not exist or may require 'docker login'": PullRegistryRefused,
		"Head \"x\": unauthorized: authentication required": PullRegistryRefused, "failed to register layer: not found": PullFailed, "i/o timeout": PullFailed,
	} {
		if got := ClassifyPull(fmt.Errorf("x: %w", &Error{Status: 200, Message: message})); got != want {
			t.Errorf("%s: %s", message, got)
		}
	}
	if ClassifyPull(&Error{Message: "socket not found"}) != PullFailed || ClassifyPull(nil) != PullFailed {
		t.Error("an error that is not Docker's")
	}
}

func TestSpecDocument(t *testing.T) {
	grace, yes := 7*time.Second, true
	d, err := ServiceSpec{Name: "a", Image: "a:1", StopGrace: &grace, Init: &yes, Memory: 5 << 20, Health: &HealthCheck{Test: []string{"CMD-SHELL", "x"}, Interval: time.Second},
		Update: &UpdateConfig{Parallelism: 1, Order: StartFirst, Monitor: time.Second, FailureAction: OnFailureRollback}, Ports: []Port{{Target: 1, Published: 2, Mode: "host"}}}.Document()
	want := `{"Name":"a","Labels":{},"TaskTemplate":{"ContainerSpec":{"Image":"a:1","Init":true,"StopGracePeriod":7000000000,"Healthcheck":{"Test":["CMD-SHELL","x"],"Interval":1000000000}},` +
		`"Resources":{"Limits":{"MemoryBytes":5242880}},"RestartPolicy":{"Condition":"any"},"ForceUpdate":0,"Runtime":"container"},"Mode":{"Replicated":{"Replicas":0}},` +
		`"UpdateConfig":{"Parallelism":1,"FailureAction":"rollback","Monitor":1000000000,"Order":"start-first"},"EndpointSpec":{"Mode":"vip","Ports":[{"TargetPort":1,"PublishedPort":2,"PublishMode":"host"}]}}`
	if err != nil || string(d) != want {
		t.Errorf("%v\n%s", err, string(d))
	}
	for name, bad := range map[string]ServiceSpec{"no name": {Image: "a"}, "no image": {Name: "a"}, "a variable without a name": {Name: "a", Image: "a", Env: []string{"=hush"}},
		"a mount without a type": {Name: "a", Image: "a", Mounts: []ServiceMount{{Source: "x", Target: "/x"}}}} {
		if _, err := bad.Document(); err == nil || strings.Contains(err.Error(), "hush") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
