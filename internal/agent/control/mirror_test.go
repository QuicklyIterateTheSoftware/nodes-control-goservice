package control

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTheWantedMirror(t *testing.T) {
	good := `{"manager":"agent","image":"registry.example/mirror:1","environment":{"QITS_MIRROR_NODE_CLIENT_ID":"me"},"secretNames":["QITS_MIRROR_NODE_CLIENT_SECRET"],"sealed":null,"sealedFor":null,"resets":{"git":2,"packages":0,"images":0},"new":1}`
	m := parseMirror(json.RawMessage(good))
	if m == nil || m.Manager != MirrorAgent || m.Resets.Git != 2 {
		t.Fatalf("%+v", m)
	}
	// What cannot be used is as none, with which the agent changes nothing. It must not end the whole list.
	for _, bad := range []string{``, `null`, `[]`, strings.Replace(good, `"agent"`, `"somebody"`, 1), strings.Replace(good, `"registry.example/mirror:1"`, `"-x"`, 1),
		strings.Replace(good, `QITS_MIRROR_NODE_CLIENT_ID`, `LD_PRELOAD`, 1), strings.Replace(good, `QITS_MIRROR_NODE_CLIENT_SECRET`, `PATH`, 1)} {
		if m := parseMirror(json.RawMessage(bad)); m != nil {
			t.Errorf("%s: %+v", bad, m)
		}
	}
}
