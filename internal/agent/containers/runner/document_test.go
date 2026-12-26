package runner

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/docjson"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const inspected = `{"Id":"abc","Name":"/x","ExecIDs":%s,"State":{"Error":"exec \"hush\\\"y\": not found, hush\"y","Health":{"Status":"healthy","FailingStreak":%d,"Log":[{"Output":"%d"}]}},
"HostConfig":{"Memory":9007199254740993,"Port":81234},"Mounts":[%s],
"Config":{"Labels":{%s},"Cmd":["--token=hush\"y","ab","<&>"],"Env":["TOKEN=hush\"y","SHORT=ab","NUMBER=1234","PATH=/usr/bin","EMPTY=","X"]}}`

func doc(t *testing.T, labels map[string]string, raw string) string {
	t.Helper()
	out, err := document([]byte(raw), labels)
	if err != nil || !json.Valid(out) || len(out) > control.MaxInspect {
		t.Fatalf("%v: %d bytes, %.200s", err, len(out), out)
	}
	return string(out)
}

func TestTheDocument(t *testing.T) {
	labels := map[string]string{labelSecrets: "TOKEN,SHORT,NUMBER"}
	a := `{"Destination":"/a"}`
	b := `{"Destination":"/b"}`
	out := doc(t, labels, fmt.Sprintf(inspected, `["1"]`, 1, 1, a+","+b, `"hush\"y":"1"`))
	for _, no := range []string{"hush", "1234", "SHORT=ab", "ExecIDs", "FailingStreak", "Output"} {
		if strings.Contains(out, no) {
			t.Errorf("%q is in it: %s", no, out)
		}
	}
	for _, yes := range []string{`"TOKEN=***"`, `"SHORT=***"`, `"NUMBER=***"`, `"PATH=/usr/bin"`, `"--token=***"`, `"ab"`, `9007199254740993`, `"healthy"`, `<&>`, `exec \"***\": not found`} {
		if !strings.Contains(out, yes) {
			t.Errorf("%s is missing: %s", yes, out)
		}
	}
	// What changes all the time does not change it, nor the order in which Docker has the mounts.
	if again := doc(t, labels, fmt.Sprintf(inspected, `null`, 7, 9, b+","+a, `"hush\"y":"1"`)); again != out {
		t.Errorf("%s\n%s", out, again)
	}
	out = doc(t, nil, fmt.Sprintf(inspected, `null`, 1, 1, a, ""))
	if strings.Contains(out, "/usr/bin") || !strings.Contains(out, `"PATH=***"`) || !strings.Contains(out, `"X=***"`) {
		t.Errorf("without the label: %s", out)
	}
	if _, err := document([]byte(`{"secret": hush`), nil); err == nil || strings.Contains(err.Error(), "hush") {
		t.Error(err)
	}
}

func TestLargeDocuments(t *testing.T) {
	long := strings.Repeat("ü", control.MaxInspect)
	many := strings.TrimSuffix(strings.Repeat(`"`+strings.Repeat("y", 600)+`",`, 3000), ",")
	var keys strings.Builder
	for i := range 30000 {
		fmt.Fprintf(&keys, `"%d":{"%d":[1]},`, i, i)
	}
	for name, raw := range map[string]string{
		"a text":  `{"Id":"abc","Config":{"Cmd":["` + long + `"],"Env":["A=hush-hush"]}}`,
		"a list":  `{"Id":"abc","Config":{"Cmd":[` + many + `],"Env":["A=hush-hush"]}}`,
		"keys":    `{"Id":"abc","Labels":{` + keys.String() + `"x":1},"Config":{"Env":["A=hush-hush"]}}`,
		"one key": `{"Id":"abc","` + long + `":1}`,
	} {
		out := doc(t, map[string]string{labelSecrets: "A"}, raw)
		if !strings.Contains(out, docjson.CutKey) || !strings.Contains(out, `"Id":"abc"`) || strings.Contains(out, "hush") {
			t.Errorf("%s: %.300s", name, out)
		}
	}
}

func TestInspect(t *testing.T) {
	w := newWorld(t)
	w.secrets[one] = containers.Secrets{Values: map[string]string{"TOKEN": "hush-hush"}}
	c := wanted(one, 1)
	c.SecretNames, c.Spec.Command = []string{"TOKEN"}, []string{"echo", "hush-hush"}
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	raw, hash, err := w.r.Inspect(t.Context(), one)
	if err != nil || hash != *w.report(one).InspectHash || strings.Contains(string(raw), "hush") || !strings.Contains(string(raw), "TOKEN=***") {
		t.Errorf("%v %s %s", err, hash, raw)
	}
	w.r.ask(true)
	w.rests()
	if *w.report(one).InspectHash != hash {
		t.Error("another hash without a change")
	}
	w.d.Exit(named(one), 0)
	w.until("the hash is another", func() bool { h := w.report(one).InspectHash; return h != nil && *h != hash })
	if _, _, err := w.r.Inspect(t.Context(), two); err == nil {
		t.Error("a document of nothing")
	}
}
