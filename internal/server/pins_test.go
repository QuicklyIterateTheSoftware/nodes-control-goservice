package server_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// qits-maintenance reads them as it reads the runners of qits-system.
func TestTheVersionsOfTheAgentsInUse(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas", "box", "spare")
	want := func(when, want string) {
		t.Helper()
		var got struct {
			GeneratedAt time.Time
			Pins        []struct {
				Image, Version string
				Targets        []struct{ Name, Reason string }
			}
		}
		e.Must(t, "qits:agent", "GET", "/nodes/api/pins", nil, &got)
		text, err := json.Marshal(got.Pins)
		if err != nil {
			t.Fatal(err)
		}
		if short := strings.NewReplacer("Image:qits/nodes-control,", "", ",Reason:RUNNING", "", "Name:", "").Replace(strings.ReplaceAll(string(text), `"`, "")); short != want || !got.GeneratedAt.Equal(e.Clock.Now()) {
			t.Errorf("%s: %s at %s, want %s", when, short, got.GeneratedAt, want)
		}
	}
	want("nobody", "[]")
	report := func(n int, name, version string) {
		t.Helper()
		body := testkit.ReportBody(27812, nil)
		body["agentVersion"] = version
		e.Must(t, "", "PUT", "/nodes/api/agent/report", body, nil, e.Agent(t, testkit.ID(n), name)...)
	}
	for _, name := range []string{"laptop", "nas", "box"} {
		e.Join(t, name, name)
	}
	want("joined, and nobody reported", "[]")
	report(1, "laptop", "2026.1224.93000")
	report(2, "nas", "2026.1130.5")
	report(3, "box", "2026.1224.93000")
	all := "[{Version:2026.1130.5,Targets:[{nas}]},{Version:2026.1224.93000,Targets:[{box},{laptop}]}]"
	want("all", all)
	e.Clock.Add(90 * 24 * time.Hour)
	want("all are away for long", all)
	report(3, "box", "dev")
	want("another version", "[{Version:2026.1130.5,Targets:[{nas}]},{Version:2026.1224.93000,Targets:[{laptop}]},{Version:dev,Targets:[{box}]}]")
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/nas", nil, nil)
	e.Join(t, "laptop", "a new laptop")
	want("one removed, one joined anew", "[{Version:dev,Targets:[{box}]}]")

	// The image is the way from a version to this repository.
	release, err := os.ReadFile("../../.config/qits/release.yml")
	if err != nil || !strings.Contains(string(release), "{ type: docker, name: qits/nodes-control,") {
		t.Errorf("no release publishes the image: %v", err)
	}
}
