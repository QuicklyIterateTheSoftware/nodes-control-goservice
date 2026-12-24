package agent

import (
	"encoding/json"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// oldestSupported is the oldest release that an update may be put back to. The runner of qits-system puts back the program
// and never the state, which has private keys. So that release has to read what this one writes.
//
// oldState and readOld are its reader, as it was. Do not change them: replace them, and testdata/oldest-state.json, when no
// node runs that release any more (`qits nodes list`).
const oldestSupported = "2026.1224.131525"

type oldState struct {
	Version   int             `json:"version"`
	URL       string          `json:"url"`
	Audience  string          `json:"audience,omitempty"`
	WireGuard []byte          `json:"wireguard"`
	Signing   []byte          `json:"signing"`
	Token     string          `json:"token,omitempty"`
	Port      int             `json:"port"`
	List      json.RawMessage `json:"list,omitempty"`
	ETag      string          `json:"etag,omitempty"`
	Addresses []netip.Addr    `json:"addresses,omitempty"`
	Results   []oldResult     `json:"results,omitempty"`
}

type oldResult struct {
	Peer            string    `json:"peer"`
	Address         string    `json:"address"`
	Port            int       `json:"port"`
	RoundTripMicros int64     `json:"roundTripMicros,omitempty"`
	TestedAt        time.Time `json:"testedAt"`
}

func readOld(raw []byte) (*oldState, bool) {
	s := &oldState{}
	ok := json.Unmarshal(raw, s) == nil && s.Version == 1 && len(s.WireGuard) == 32 && len(s.Signing) == 32 && oldURL(s.URL)
	return s, ok
}

func oldURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && strings.Trim(u.Path, "/") == "" && u.RawQuery == "" && u.Fragment == ""
}

func TestTheOldestSupportedReleaseReadsTheState(t *testing.T) {
	s, err := newState("https://nodes.example.org")
	if err != nil {
		t.Fatal(err)
	}
	s.Audience, s.Token, s.Port, s.List, s.ETag = "nodes-control.example.org", "a hash", 27812, json.RawMessage(`{"version":1}`), `"1"`
	s.Addresses = []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	s.OtherAddresses = []netip.Addr{netip.MustParseAddr("192.0.2.3")}
	s.ServiceKey = make([]byte, 32)
	s.Results = []control.TestResult{{Peer: "a", Address: "192.0.2.2", Port: 1, RoundTripMicros: 5, TestedAt: time.Unix(1e9, 0).UTC()}}
	for i := range reflect.TypeFor[State]().NumField() {
		if reflect.ValueOf(*s).Field(i).IsZero() {
			t.Fatalf("give %s a value here: the state of this test has to be a whole one", reflect.TypeFor[State]().Field(i).Name)
		}
	}
	dir := t.TempDir()
	if err := s.Save(dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(File(dir))
	if err != nil {
		t.Fatal(err)
	}
	old, ok := readOld(raw)
	if !ok {
		t.Fatalf("%s does not read the state: an agent that is put back would not start", oldestSupported)
	}
	if !reflect.DeepEqual(old.WireGuard, s.WireGuard) || !reflect.DeepEqual(old.Signing, s.Signing) || old.URL != s.URL || old.Audience != s.Audience ||
		old.Token != s.Token || old.Port != s.Port || string(old.List) != string(s.List) || old.ETag != s.ETag || !reflect.DeepEqual(old.Addresses, s.Addresses) ||
		len(old.Results) != 1 || old.Results[0] != oldResult(s.Results[0]) {
		t.Errorf("%s reads something else from the state", oldestSupported)
	}
}

// The other direction: an update finds the state of the oldest release.
func TestTheStateOfTheOldestSupportedRelease(t *testing.T) {
	raw, err := os.ReadFile("testdata/oldest-state.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := readOld(raw); !ok {
		t.Fatalf("the fixture is no state of %s", oldestSupported)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Port != 27812 || s.ETag == "" || len(s.Addresses) != 1 || len(s.Results) != 1 {
		t.Error("a field was not read")
	}
	if l, err := s.list(); err != nil || len(l.Peers) == 0 {
		t.Errorf("its list: %v", err)
	}
}
