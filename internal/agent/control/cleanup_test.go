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
