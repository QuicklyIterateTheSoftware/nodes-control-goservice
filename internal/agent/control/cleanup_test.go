package control_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// What is wrong in it cleans nothing, and the rest of the list counts all the same.
func TestTheWantedCleanup(t *testing.T) {
	const good = `{"remove":true,"unusedForSeconds":86400,"imagePrefixes":["registry.example.org/qits/"],"registryPrefix":"registry.example.org/"}`
	parse := func(cleanup string) *control.WantedCleanup {
		t.Helper()
		l, err := control.ParseWanted([]byte(listOf(`"cleanup":`+cleanup+`,`)), listNode)
		if err != nil {
			t.Fatalf("%s: %v", cleanup, err)
		}
		raw, _ := json.Marshal(l)
		if two, err := control.ParseWanted(raw, listNode); err != nil || !reflect.DeepEqual(l, two) {
			t.Errorf("written and read again: %+v %v", two, err)
		}
		return l.Cleanup
	}
	want := &control.WantedCleanup{Remove: true, UnusedForSeconds: 86400, ImagePrefixes: []string{"registry.example.org/qits/"}, RegistryPrefix: "registry.example.org/"}
	if got := parse(good); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	if l, err := control.ParseWanted([]byte(listOf("")), listNode); err != nil || l.Cleanup != nil {
		t.Errorf("from an older service: %+v %v", l, err)
	}
	for _, without := range []string{`"remove":true,`, `true`} {
		if got := parse(strings.Replace(good, without, map[string]string{"true": "false"}[without], 1)); got == nil || got.Remove {
			t.Errorf("%+v", got)
		}
	}
	if got := parse(strings.Replace(good, `"registryPrefix":"registry.example.org/"`, `"registryPrefix":" "`, 1)); got == nil || got.RegistryPrefix != "" {
		t.Errorf("%+v", got)
	}
	for name, bad := range map[string]string{
		"null": "null", "a text": `"x"`, "no time": strings.Replace(good, "86400", "0", 1), "less than none": strings.Replace(good, "86400", "-5", 1), "a time as text": strings.Replace(good, "86400", `"86400"`, 1),
		"for ever": strings.Replace(good, "86400", "9000000000000000000", 1), "no prefix": strings.Replace(good, `"registry.example.org/qits/"`, "", 1),
		"an empty one": strings.Replace(good, `["`, `["","`, 1), "a blank one": strings.Replace(good, `["`, `["  ","`, 1), "no prefixes": `{"remove":true,"unusedForSeconds":86400}`,
	} {
		if got := parse(bad); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A run that cannot be right is none, and the rest of the clean-up counts all the same.
func TestTheRunOfACleanup(t *testing.T) {
	const good = "22222222-0000-4000-8000-000000000001"
	parse := func(run string) *control.WantedCleanup {
		l, err := control.ParseWanted([]byte(listOf(`"cleanup":{"remove":true,"unusedForSeconds":86400,"imagePrefixes":["registry.qits.example.org/qits/"],"registryPrefix":"registry.qits.example.org/"`+run+`},`)), listNode)
		if err != nil {
			t.Fatal(err)
		}
		return l.Cleanup
	}
	for run, want := range map[string]*control.WantedCleanupRun{
		``:            nil,
		`,"run":null`: nil,
		`,"run":{"id":"` + good + `","remove":true,"unusedForSeconds":600}`:     {ID: good, Remove: true, UnusedForSeconds: 600},
		`,"run":{"id":"` + good + `","unusedForSeconds":2592000}`:               {ID: good, UnusedForSeconds: 2592000},
		`,"run":{"id":"` + good + `","remove":true,"unusedForSeconds":599}`:     nil,
		`,"run":{"id":"` + good + `","remove":true,"unusedForSeconds":2592001}`: nil,
		`,"run":{"id":"` + good + `","remove":true}`:                            nil,
		`,"run":{"id":"x","remove":true,"unusedForSeconds":600}`:                nil,
	} {
		c := parse(run)
		if c == nil || !c.Remove || c.UnusedForSeconds != 86400 {
			t.Fatalf("%s: %+v", run, c)
		}
		if (c.Run == nil) != (want == nil) || want != nil && *c.Run != *want {
			t.Errorf("%s: %+v", run, c.Run)
		}
	}
}
