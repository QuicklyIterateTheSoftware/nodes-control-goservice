package control

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func testKey(n byte) string { return base64.StdEncoding.EncodeToString(append(make([]byte, 31), n)) }

// What is wrong with one device closes that one, and no other and not the network.
func TestDevicesInTheList(t *testing.T) {
	list := func(self string) string {
		return fmt.Sprintf(`{"version":1,"revision":7,"network":{"cidr":"100.97.0.0/24","mtu":1280},
			"self":{"id":"me","name":"me","address":"100.97.0.1","publicKey":%q,"role":"gateway","endpoints":[],"allowedPorts":[]%s},
			"peers":[{"id":"you","name":"you","address":"100.97.0.2","publicKey":%q,"role":"node","endpoints":[],"devices":[{"id":"x","address":"100.99.0.99","publicKey":%q}]}]}`, testKey(1), self, testKey(2), testKey(99))
	}
	device := func(id, address, key string) string {
		return fmt.Sprintf(`{"id":%q,"address":%q,"publicKey":%q,"later":1}`, id, address, key)
	}
	l, err := ParseList([]byte(list("")), testKey(1))
	if err != nil || l.Self.Devices != nil {
		t.Fatal(l, err)
	}
	all := []string{
		device("one", "100.99.0.1", testKey(11)),
		`7`, `null`, `{}`, device("", "100.99.0.2", testKey(12)), device("a b", "100.99.0.2", testKey(12)),
		device("a", "100.97.0.9", testKey(12)), device("a", "100.99.1.2", testKey(12)), device("a", "100.99.0.0", testKey(12)), device("a", "100.99.0.255", testKey(12)),
		device("a", "::ffff:100.99.0.2", testKey(12)), device("a", "100.99.0.2/32", testKey(12)),
		device("a", "100.99.0.2", "short"), device("a", "100.99.0.2", testKey(12)+"\nallowed_ip=0.0.0.0/0"),
		device("a", "100.99.0.2", testKey(1)), device("a", "100.99.0.2", testKey(2)), device("you", "100.99.0.2", testKey(12)), // those of nodes
		device("one", "100.99.0.2", testKey(12)), device("a", "100.99.0.1", testKey(12)), device("a", "100.99.0.2", testKey(11)),
		device("last", "100.99.0.254", testKey(13)),
	}
	if l, err = ParseList([]byte(list(`,"devices":[`+strings.Join(all, ",")+`]`)), testKey(1)); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(l.Self.Devices); got != fmt.Sprintf("[{one 100.99.0.1 %s} {last 100.99.0.254 %s}]", testKey(11), testKey(13)) {
		t.Error(got)
	}
	if raw, _ := json.Marshal(Report{}); strings.Contains(string(raw), "devices") {
		t.Errorf("a node without devices reports %s", raw)
	}
	raw, err := os.ReadFile("../../../golden-masters/an-entrance-for-devices-asked-by-the-agent-of-its-node/getAgentPeers.json")
	var recorded struct{ Self struct{ PublicKey string } }
	if err != nil || json.Unmarshal(raw, &recorded) != nil {
		t.Fatal(err)
	}
	if l, err := ParseList(raw, recorded.Self.PublicKey); err != nil || len(l.Self.Devices) == 0 {
		t.Errorf("the recorded entrance: %+v %v", l, err)
	}
}
