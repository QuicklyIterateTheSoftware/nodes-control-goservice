package control_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// A wrong share or use closes itself, and the rest of the list counts.
func TestSharesInTheList(t *testing.T) {
	raw := recording(t, "a-trial-of-a-shared-network-asked-by-the-agent-of-the-node/getAgentPeers.json")
	with := func(own, peers, uses string) *control.List {
		t.Helper()
		var doc map[string]any
		_ = json.Unmarshal([]byte(raw), &doc)
		array := func(s string) (out []any) {
			if err := json.Unmarshal([]byte("["+s+"]"), &out); err != nil {
				t.Fatal(err, s)
			}
			return out
		}
		doc["self"].(map[string]any)["shares"], doc["self"].(map[string]any)["uses"] = array(own), array(uses)
		doc["peers"].([]any)[0].(map[string]any)["shares"] = array(peers)
		changed, _ := json.Marshal(doc)
		l, err := control.ParseList(changed, testkit.Key("laptop"))
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	share := func(subnet, more string) string { return fmt.Sprintf(`{"subnet":%q%s}`, subnet, more) }
	use := func(subnet, state, id, seconds string) string {
		return fmt.Sprintf(`{"subnet":%q,"state":%q,"id":%q,"seconds":%s}`, subnet, state, id, seconds)
	}
	const apps = "10.231.0.0/20"
	good := share(apps, `,"check":"10.231.7.33:443"`)
	l := with(share("172.16.32.0/24", `,"network":"test"`), good, use(apps, "trial", "a", "600")+","+use("172.16.32.0/24", "on", "b", "600"))
	by, s := l.Sharer(l.Self.Uses[0].Subnet)
	if len(l.Self.Shares) != 1 || l.Self.Shares[0].Network != "test" || len(l.Self.Uses) != 2 || l.Self.Uses[0].On || !l.Self.Uses[1].On || by.ID != l.Peers[0].ID || s.Check.String() != "10.231.7.33:443" {
		t.Errorf("%+v", l)
	}
	if l.Self.Shares[0].Users != nil {
		t.Errorf("without users, of a service of before: %+v", l.Self.Shares[0])
	}
	if s := with(share(apps, `,"users":[]`), "", "").Self.Shares[0]; s.Users == nil || len(s.Users) != 0 {
		t.Errorf("used by nobody: %+v", s)
	}
	if s := with(share(apps, `,"users":["100.97.0.2"]`), "", "").Self.Shares[0]; len(s.Users) != 1 || s.Users[0].String() != "100.97.0.2" {
		t.Errorf("%+v", s)
	}
	if l := with(share(apps, `,"users":["x"]`), "", ""); len(l.Self.Shares) != 0 {
		t.Errorf("users that cannot be read: %+v", l.Self.Shares)
	}
	const until = "2100-01-01T00:00:00Z"
	for raw, want := range map[string]control.UploadLimit{
		`{"mbit":60,"until":null}`: {Mbit: 60}, `{"mbit":60,"until":"` + until + `"}`: {Mbit: 60, Until: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)},
		`null`: {}, `{}`: {}, `7`: {}, `{"mbit":-1}`: {}, `{"mbit":"60"}`: {}, `{"mbit":60,"until":"soon"}`: {},
	} {
		if l := with(share(apps, `,"uploadLimit":`+raw), "", ""); len(l.Self.Shares) != 1 || l.Self.Shares[0].Uploads != want {
			t.Errorf("the upload limit %s: %+v", raw, l.Self.Shares)
		}
	}
	for _, bad := range []string{
		"0.0.0.0/0", "10.0.0.0/8", "10.230.0.0/15", "10.231.0.0/29", "8.8.0.0/20", "100.96.0.0/24", "100.97.0.0/24", "100.64.0.0/16", "10.231.0.1/20", "172.32.0.0/16", "192.169.0.0/24",
		"127.0.0.0/16", "169.254.0.0/16", "224.0.0.0/16", "fd00::/20", "::ffff:10.231.0.0/112", "x", "",
	} {
		if l := with(share(bad, ""), share(bad, ""), use(bad, "on", "a", "600")); len(l.Self.Shares) != 0 || len(l.Peers[0].Shares) != 0 || len(l.Self.Uses) != 0 {
			t.Errorf("%q is taken: %+v", bad, l)
		}
	}
	if l := with(share("10.231.4.0/24", ""), good, use(apps, "on", "a", "600")); len(l.Peers[0].Shares) != 0 || len(l.Self.Uses) != 0 {
		t.Errorf("two that overlap: %+v", l)
	}
	for _, bad := range []string{
		use("10.232.0.0/20", "on", "a", "600"), use(apps, "maybe", "a", "600"), use(apps, "on", "", "600"), use(apps, "on", "a b", "600"), use(apps, "trial", "a", "0"),
		use(apps, "trial", "a", "3601"), use(apps, "trial", "a", `"1"`), `7`, `null`,
	} {
		if l := with("", good, bad); len(l.Self.Uses) != 0 || len(l.Peers[0].Shares) != 1 {
			t.Errorf("%s is taken: %+v", bad, l)
		}
	}
	if l := with("", good, use(apps, "trial", "a", "600")+","+use(apps, "on", "b", "600")); len(l.Self.Uses) != 1 || l.Self.Uses[0].ID != "a" {
		t.Errorf("one subnet twice: %+v", l)
	}
	for _, check := range []string{`"10.232.0.1:443"`, `"10.231.7.33"`, `"10.231.7.33:0"`, `"example.org:443"`, `null`} {
		if l := with("", share(apps, `,"check":`+check), ""); len(l.Peers[0].Shares) != 1 || l.Peers[0].Shares[0].Check.IsValid() {
			t.Errorf("the check %s: %+v", check, l.Peers[0].Shares)
		}
	}
	if !strings.Contains(raw, `"uses"`) { // else nothing above changed what the service sends
		t.Error("the recording has no use")
	}
}
