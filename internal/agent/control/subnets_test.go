package control_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func TestTheNewSwarm(t *testing.T) {
	const good = `{"id":"55555555-0000-4000-8000-000000000001","subnet":"172.16.0.0/20","networkSize":24}`
	parse := func(swarm string) (*control.WantedList, error) {
		return control.ParseWanted([]byte(listOf(`"newSwarm":`+swarm+`,`)), listNode)
	}
	if l, err := control.ParseWanted([]byte(listOf("")), listNode); err != nil || l.NewSwarm != nil {
		t.Errorf("from an older service: %+v %v", l, err)
	}
	if l, err := parse("null"); err != nil || l.NewSwarm != nil {
		t.Errorf("none: %+v %v", l, err)
	}
	l, err := parse(good)
	if err != nil || *l.NewSwarm != (control.WantedSwarm{ID: "55555555-0000-4000-8000-000000000001", Subnet: "172.16.0.0/20", NetworkSize: 24}) {
		t.Fatalf("%+v %v", l, err)
	}
	raw, _ := json.Marshal(l)
	if two, err := control.ParseWanted(raw, listNode); err != nil || !reflect.DeepEqual(l, two) {
		t.Errorf("written and read again: %+v %v", two, err)
	}
	for name, x := range map[string][2]string{
		"an id": {"55555555-0000-4000-8000-000000000001", "x"}, "no prefix": {"172.16.0.0/20", "172.16.0.0"}, "an address in it": {"172.16.0.0/20", "172.16.1.0/20"}, "IPv6": {"172.16.0.0/20", "fd00::/20"},
		"IPv4 as IPv6": {"172.16.0.0/20", "::ffff:172.16.0.0/20"}, "zeros": {"/20", "/020"}, "no size": {`,"networkSize":24`, ""}, "the size of the whole": {":24", ":20"}, "too small a size": {":24", ":30"}, "a wrong kind": {":24", `:"24"`},
	} {
		if l, err := parse(strings.Replace(good, x[0], x[1], 1)); err == nil {
			t.Errorf("%s was taken: %+v", name, l.NewSwarm)
		}
	}
	for _, size := range []string{"21", "29"} {
		if _, err := parse(strings.Replace(good, ":24", ":"+size, 1)); err != nil {
			t.Error(err)
		}
	}
}
