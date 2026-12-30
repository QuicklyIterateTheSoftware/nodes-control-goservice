package control_test

import (
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// A node whose clock is an hour ahead sends its times by the service's clock, from the first report on.
func TestTheTimesOfTheUseAreTheServices(t *testing.T) {
	real := time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)
	var got control.ContainersUsage
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": control.ClockSkew, "message": "x", "serverTime": real})
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	_, key, _ := ed25519.GenerateKey(nil)
	ahead := real.Add(time.Hour)
	c := &control.Client{Base: srv.URL + "/nodes/api/agent", Audience: "x", HTTP: srv.Client(), Now: func() time.Time { return ahead }, ID: "n", Key: key}
	sent := control.ContainersUsage{Node: &control.MachineUsage{At: ahead},
		Containers: []control.ContainerUsage{{StartedAt: ahead.Add(-time.Minute), At: ahead, EndedAt: &ahead}, {At: ahead}}}
	if err := c.PutContainersUsage(t.Context(), sent); err != nil {
		t.Fatal(err)
	}
	one := got.Containers[0]
	if !got.Node.At.Equal(real) || !one.At.Equal(real) || !one.StartedAt.Equal(real.Add(-time.Minute)) || !one.EndedAt.Equal(real) || got.Containers[1].EndedAt != nil {
		t.Errorf("%+v %+v", got.Node, got.Containers)
	}
	if !sent.Containers[0].At.Equal(ahead) || !sent.Node.At.Equal(ahead) {
		t.Error("what was sent is changed, and would be shifted again with the next try")
	}
}
