package control_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const (
	listNode   = "0198c0de-0000-7000-8000-000000000001"
	serviceID  = "44444444-0000-4000-8000-000000000001"
	theService = `{ "id": "44444444-0000-4000-8000-000000000001", "generation": 4, "operation": "deploy", "wanted": "running", "consumer": "qits-deployments", "name": "dev-example",
  "application": null, "replicas": 0, "settled": false, "begun": true, "recreate": false, "dataNodes": ["9gfwa51y4mfoxbm5bqqd1ys4h"],
  "definition": { "consumer": "qits-deployments", "swarm": "abc", "name": "dev-example", "deployment": "7c1c", "replicas": 1, "image": "registry.example.org/example:1", "node": null, "memoryMb": 256,
    "entrypoint": null, "command": ["run"], "environment": {"LOG": "info"}, "labels": {"app": "example"}, "containerLabels": {"deployment": "7c1c"}, "capabilities": ["NET_ADMIN"], "sysctls": {"net.x": "1"},
    "networks": [ {"name": "example-net", "aliases": ["example"], "create": {"encrypted": true, "subnet": "10.231.0.0/20", "labels": {}}}, {"name": "container", "create": null} ],
    "dns": {"servers": [], "resolver": {"service": "dev-dns", "network": "example-net"}}, "health": {"command": "true", "startPeriodSeconds": 60}, "update": {"order": "start-first", "monitorSeconds": 60},
    "stopGraceSeconds": 0, "volumes": [ {"name": "example-data", "path": "/data"} ], "binds": [ {"source": "/etc/hosts", "path": "/hosts", "readOnly": true} ], "ports": [ {"target": 80, "published": null} ],
    "secretFiles": [ {"secret": "tls-1", "path": "tls.key", "mode": 288} ], "volatile": {"environment": ["VERSION"], "containerLabels": ["deployment"]} },
  "secretNames": ["TOKEN"], "sealed": "c2VhbGVk", "sealedFor": "bm9kZS1rZXktb2YtYm94LTAwMDAwMDAwMDAwMDAwMDA=" }`
)

func listOf(services string) string {
	return `{"version":1,"revision":1,"network":{"id":"` + listNode + `","name":"n"},"containers":[],` + services + `"removals":[{"kind":"service","id":"x"}],"logs":[]}`
}

func TestTheWantedServices(t *testing.T) {
	parse := func(services string) (*control.WantedList, error) {
		return control.ParseWanted([]byte(listOf(services)), listNode)
	}
	if l, err := parse(""); err != nil || l.Services != nil || l.Removals[0].Kind != control.RemoveService {
		t.Errorf("without services: %+v %v", l, err)
	}
	l, err := parse(`"services":[` + theService + `],`)
	if err != nil {
		t.Fatal(err)
	}
	s := l.Services[0]
	d := s.Definition
	if s.Name != "dev-example" || s.Application != "" || *s.Replicas != 0 || !s.Begun || d.MemoryMb != 256 || d.StopGraceSeconds != 0 || d.TimeoutSeconds != 180 || d.Node != "" ||
		d.Health.IntervalSeconds != 30 || d.Health.Retries != 3 || d.Health.StartPeriodSeconds != 60 || d.Update.Order != "start-first" || d.DNS.Resolver.Service != "dev-dns" ||
		d.Ports[0] != (control.ServicePort{Target: 80, Protocol: "tcp", Mode: "ingress"}) || d.SecretFiles[0].Mode != 0o440 || d.SecretFiles[0].UID != "0" || d.Networks[1].Create != nil {
		t.Errorf("%+v %+v", s, d)
	}
	raw, _ := json.Marshal(l)
	if two, err := control.ParseWanted(raw, listNode); err != nil || !reflect.DeepEqual(l, two) {
		t.Errorf("written and read again: %+v %v", two, err)
	}
	if l, err := parse(`"services":[{"id":"` + serviceID + `","generation":1,"operation":"deploy","wanted":"running","consumer":"c","name":"a","replicas":1,"definition":{"name":"a","image":"b"}}],`); err != nil {
		t.Error(err)
	} else if d := l.Services[0].Definition; d.Replicas != 1 || d.Update != (control.ServiceUpdate{Order: "stop-first", MonitorSeconds: 5}) || d.StopGraceSeconds != 10 {
		t.Errorf("the defaults: %+v", d)
	}
	for name, good := range map[string]string{
		"a takeover": `{"id":"` + serviceID + `","generation":1,"operation":"takeover","wanted":"running","consumer":"c","name":null,"application":"dev:x","replicas":null,"definition":null,"secretNames":[],"sealed":null,"sealedFor":null}`,
		"an ended":   `{"id":"` + serviceID + `","generation":1,"wanted":"ended","name":"a","definition":{"image":""}}`, "a released": `{"id":"` + serviceID + `","generation":1,"wanted":"released"}`,
		"secrets for another node": strings.Replace(strings.Replace(theService, `"c2VhbGVk"`, "null", 1), `"bm9kZS1rZXktb2YtYm94LTAwMDAwMDAwMDAwMDAwMDA="`, "null", 1),
	} {
		if _, err := parse(`"services":[` + good + `],`); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, x := range map[string][2]string{
		"an id": {serviceID, "../x"}, "no generation": {`"generation": 4`, `"generation": 0`}, "a wish": {`"running"`, `"stopped"`}, "an operation": {`"deploy"`, `"remove"`}, "a name": {`"name": "dev-example",`, `"name": "a/b",`},
		"another name": {`"name": "dev-example",`, `"name": "other",`}, "no definition": {`"definition"`, `"other"`}, "no replicas": {`"replicas": 0`, `"replicas": null`}, "an image": {"registry.example.org/example:1", "-x"},
		"an own label": {`"app": "example"`, `"qits.nodes.id": "x"`}, "an own label of a container": {`"deployment": "7c1c"}`, `"qits.nodes.id": "7c1c"}`}, "the host's network": {`"container", "create"`, `"host", "create"`},
		"a directory as a volume": {`"example-data"`, `"/etc"`}, "a container's volume": {`"example-data"`, `"nodes-x"`}, "a path": {`"/data"`, `"data"`}, "a bind": {`"/etc/hosts"`, `"etc"`}, "a port": {`"target": 80`, `"target": 0`},
		"a protocol": {`"published": null`, `"protocol": "x"`}, "a secret outside": {`"tls.key"`, `"../x"`}, "a mode": {"288", "512"}, "a capability": {`"NET_ADMIN"`, `"a b"`}, "a subnet": {"10.231.0.0/20", "x"},
		"DNS that is none": {`"servers": []`, `"servers": ["x"]`}, "memory": {`"memoryMb": 256`, `"memoryMb": 3`}, "an order": {"start-first", "x"}, "a health check": {`"command": "true"`, `"command": ""`},
		"secrets for nobody": {`"sealed": "c2VhbGVk"`, `"sealed": null`}, "secrets that are none": {"c2VhbGVk", "%hush"}, "a node": {`"9gfwa51y4mfoxbm5bqqd1ys4h"`, `"a b"`}, "a variable": {`"LOG": "info"`, `"A=B": "hush"`},
	} {
		if !strings.Contains(theService, x[0]) {
			t.Fatalf("no %s in the service", x[0])
		}
		if l, err := parse(`"services":[` + strings.Replace(theService, x[0], x[1], 1) + `],`); err == nil {
			t.Errorf("%s was taken: %+v", name, l.Services[0])
		} else if strings.Contains(err.Error(), "hush") || name != "an id" && !strings.Contains(err.Error(), serviceID) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := parse(`"services":[` + theService + "," + theService + `],`); err == nil {
		t.Error("one service twice")
	}
}

func TestTheCallsAboutServices(t *testing.T) {
	var path, hash, body, answer string
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path, hash, body = r.Method+" "+r.URL.Path, r.Header.Get(control.InspectHash), string(raw)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := &control.Client{Base: srv.URL, HTTP: http.DefaultClient, Now: time.Now, ID: listNode, Key: signer("laptop")}
	answer = `{"inspect":["11111111-0000-4000-8000-000000000001"],"inspectServices":["` + serviceID + `","../x"]}`
	node := "n"
	report := control.ContainersReport{Docker: &control.Docker{Version: "29", Swarm: "manager", SwarmNodeID: &node}, VolumeNames: []string{"v"}, TaskContainers: []control.TaskContainer{{ID: "c", Task: "t"}},
		Swarm: &control.ReportedSwarm{ID: "s", Managers: 1, Services: []control.ReportedService{{ID: serviceID, State: control.StateDegraded, Result: &control.ServiceResult{Generation: 1, Outcome: control.OutcomePending}}}}}
	both, err := c.PutContainersReport(t.Context(), report)
	if err != nil || len(both.Containers) != 1 || len(both.Services) != 1 || both.Services[0] != serviceID {
		t.Errorf("%+v %v", both, err)
	}
	want := `"volumeNames":["v"],"containerNetworks":[],"taskContainers":[{"id":"c","task":"t","state":"","health":"","exitCode":null,"outOfMemory":false}],` +
		`"swarm":{"id":"s","managers":1,"nodes":[],"upstreamDns":[],"revision":0,"unmanaged":[],"services":[{"id":"` + serviceID + `","name":"","consumer":null,"generation":0,"state":"degraded","problem":null,` +
		`"image":"","replicas":0,"running":0,"update":null,"inspectHash":null,"tasks":[],"result":{"generation":1,"outcome":"pending","kept":false,"reason":null,"problem":null,"failedTasks":[],"imageDigest":null,"at":null},"live":null}],"abilities":["compare","existing-secret","healthy-since","image-here","live","service-directories","service-logs"]},"directories":false}`
	if !strings.HasSuffix(body, want) || !strings.Contains(body, `"swarmNodeId":"n"`) {
		t.Errorf("%s", body)
	}
	if report.Swarm.Services[0].Tasks != nil || report.Swarm.Services[0].Result.FailedTasks != nil {
		t.Error("the caller's report was changed")
	}
	status, answer = 204, ""
	if err := c.PutServiceInspect(t.Context(), serviceID, "h", make([]byte, control.MaxServiceInspect)); err != nil || path != "PUT /nodes/api/agent/services/"+serviceID+"/inspect" || hash != "h" {
		t.Errorf("%s %s %v", path, hash, err)
	}
	if err := c.PutServiceInspect(t.Context(), serviceID, "h", make([]byte, control.MaxServiceInspect+1)); !errors.Is(err, control.ErrTooLarge) {
		t.Error(err)
	}
}
