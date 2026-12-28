package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestDefaultsOfTheHealthCheck(t *testing.T) {
	check := func(numbers string) ServiceDocument {
		return ServiceDocument(`{"Name":"a","TaskTemplate":{"ContainerSpec":{"Image":"a:1","Healthcheck":{"Test":["CMD-SHELL","x"]` + numbers + `}}}}`)
	}
	const defaults = `,"Interval":30000000000,"Timeout":30000000000,"StartPeriod":0,"StartInterval":5000000000,"Retries":3`
	none, own := &HealthCheck{}, &HealthCheck{Test: []string{"CMD", "y"}, Timeout: 10 * time.Second, StartPeriod: time.Minute, Retries: 5}
	for name, c := range map[string]struct {
		a, b  string
		image *HealthCheck
		same  bool
	}{
		"Docker's own numbers":                          {"", defaults, none, true},
		"a timeout of 30 s":                             {"", `,"Timeout":30000000000`, none, true},
		"another timeout":                               {"", `,"Timeout":31000000000`, none, false},
		"30 s and an image that is not known":           {"", `,"Timeout":30000000000`, nil, false},
		"0 and an image that is not known":              {"", `,"Timeout":0`, nil, true},
		"30 s where the image has 10 s":                 {"", `,"Timeout":30000000000`, own, false},
		"what the image has":                            {"", `,"Timeout":10000000000,"StartPeriod":60000000000,"Retries":5`, own, true},
		"a start period that the image has, and none":   {`,"StartPeriod":60000000000`, "", own, true},
		"three failures, and five that the image wants": {`,"Retries":3`, "", own, false},
	} {
		but := Ignoring{Health: c.image}
		if SameTasks(check(c.a), check(c.b), but) != c.same || SameTasks(check(c.b), check(c.a), but) != c.same {
			t.Errorf("%s: same is not %v", name, c.same)
		}
		if d, ok := Differences(check(c.a), check(c.b), but); !ok || (len(d) == 0) != c.same {
			t.Errorf("%s: %+v", name, d)
		}
	}
}

func TestDifferences(t *testing.T) {
	const template = `"TaskTemplate":{"ContainerSpec":{"Image":"a:1","Env":["A=hush1","B=hush2"],"Labels":{"l":"hush3","v":"1"},"Sysctls":{"net.a":"1"},"Groups":["998"],"CapabilityAdd":["CAP_NET_ADMIN"],
		"Mounts":[{"Type":"volume","Source":"data","Target":"/data"},{"Type":"bind","Source":"/a","Target":"/a"}],"Secrets":[{"SecretID":"s1","SecretName":"one","File":{"Name":"tls.key","UID":"0","GID":"0","Mode":288}}],
		"Healthcheck":{"Test":["CMD-SHELL","x"],"Interval":3000000000}},"Resources":{"Limits":{"MemoryBytes":268435456}},"Networks":[{"Target":"n1","Aliases":["a"]}]}`
	const base = `{"Name":"a","Labels":{"app":"hush4"},` + template + `,"Mode":{"Replicated":{"Replicas":1}},"UpdateConfig":{"Parallelism":1,"Order":"start-first"},
		"EndpointSpec":{"Mode":"vip","Ports":[{"TargetPort":5353,"PublishedPort":53,"Protocol":"udp","PublishMode":"host"}]}}`
	but := Ignoring{Env: []string{"B"}, ContainerLabels: []string{"v"}, Image: true, Placement: true, Health: &HealthCheck{}}
	for _, c := range []struct{ old, new, want string }{
		{`"a:1"`, `"a:1"`, ""},
		{`["A=hush1","B=hush2"]`, `["B=hush2","A=hush1"]`, ""},
		{`"Interval":3000000000`, `"Interval":3000000000,"Timeout":30000000000`, ""},
		{`"Order":"start-first"`, `"Order":"start-first","Monitor":5000000000,"FailureAction":"pause"`, ""},
		{"A=hush1", "A=hush9", "TaskTemplate.ContainerSpec.Env A changed tasks"},
		{"B=hush2", "B=hush9", "TaskTemplate.ContainerSpec.Env B changed"},
		{`"A=hush1",`, `"C=hush9",`, "TaskTemplate.ContainerSpec.Env A removed tasks, TaskTemplate.ContainerSpec.Env C added tasks"},
		{`"v":"1"`, `"v":"2"`, "TaskTemplate.ContainerSpec.Labels v changed"},
		{`"l":"hush3"`, `"l":"hush9"`, "TaskTemplate.ContainerSpec.Labels l changed tasks"},
		{`"hush4"`, `"hush9"`, "Labels app changed"},
		{`"a:1"`, `"a:2"`, "TaskTemplate.ContainerSpec.Image  changed"},
		{`"net.a":"1"`, `"net.b":"1"`, "TaskTemplate.ContainerSpec.Sysctls net.a removed tasks, TaskTemplate.ContainerSpec.Sysctls net.b added tasks"},
		{`"998"`, `"998","1"`, "TaskTemplate.ContainerSpec.Groups 1 added tasks"},
		{`"CAP_NET_ADMIN"`, `"NET_ADMIN","NET_RAW"`, "TaskTemplate.ContainerSpec.CapabilityAdd NET_RAW added tasks"},
		{`"Target":"/data"`, `"Target":"/data","ReadOnly":true`, "TaskTemplate.ContainerSpec.Mounts.volume /data changed tasks"},
		{`,{"Type":"bind","Source":"/a","Target":"/a"}`, ``, "TaskTemplate.ContainerSpec.Mounts.bind /a removed tasks"},
		{`"SecretID":"s1"`, `"SecretID":"s2"`, "TaskTemplate.ContainerSpec.Secrets tls.key changed tasks"},
		{`"Aliases":["a"]`, `"Aliases":["a","b"]`, "TaskTemplate.Networks n1 changed tasks"},
		{`"PublishedPort":53`, `"PublishedPort":54`, "EndpointSpec.Ports 53:5353/udp removed tasks, EndpointSpec.Ports 54:5353/udp added tasks"},
		{`"Interval":3000000000`, `"Interval":4000000000`, "TaskTemplate.ContainerSpec.Healthcheck.Interval  changed tasks"},
		{"268435456", "268435457", "TaskTemplate.Resources.Limits.MemoryBytes  changed tasks"},
		{`"Replicas":1`, `"Replicas":2`, "Mode.Replicated.Replicas  changed"},
		{`"Order":"start-first"`, `"Order":"stop-first"`, "UpdateConfig.Order  removed"},
		{`"Networks"`, `"Placement":{"Constraints":["node.id==x"]},"Networks"`, "TaskTemplate.Placement.Constraints  added"},
		{`"Networks"`, `"Later":{"Odd":"hush9"},"Networks"`, "TaskTemplate.Later.Odd  added tasks"},
	} {
		if !strings.Contains(base, c.old) {
			t.Fatalf("no %s", c.old)
		}
		other := ServiceDocument(strings.Replace(base, c.old, c.new, 1))
		all, ok := Differences(ServiceDocument(base), other, but)
		var got []string
		tasks := false
		for _, d := range all {
			line := fmt.Sprintf("%s %s %s", d.Field, d.Name, d.Change)
			if d.Tasks {
				line, tasks = line+" tasks", true
			}
			got = append(got, line)
		}
		if text := strings.Join(got, ", "); !ok || text != c.want || strings.Contains(text, "hush") {
			t.Errorf("%s -> %s: %q, not %q", c.old, c.new, text, c.want)
		}
		if same := SameTasks(ServiceDocument(base), other, but); same == tasks {
			t.Errorf("%s -> %s: the same tasks is %v", c.old, c.new, same)
		}
	}
	if _, ok := Differences(ServiceDocument(base), ServiceDocument("{"), but); ok {
		t.Error("no JSON")
	}
}
