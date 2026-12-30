package figures

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
)

// store answers as qits-observability does.
type store struct {
	calls  []*colmetricspb.ExportMetricsServiceRequest
	refuse int64
	status int
}

func (s *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body colmetricspb.ExportMetricsServiceRequest
	if r.URL.Path != "/v1/metrics" || proto.Unmarshal(raw, &body) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.calls = append(s.calls, &body)
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	answer := &colmetricspb.ExportMetricsServiceResponse{}
	if s.refuse > 0 {
		answer.PartialSuccess = &colmetricspb.ExportMetricsPartialSuccess{RejectedDataPoints: s.refuse, ErrorMessage: "another service's name"}
	}
	out, _ := proto.Marshal(answer)
	_, _ = w.Write(out)
}

func attributes(list []*commonpb.KeyValue) map[string]string {
	out := map[string]string{}
	for _, a := range list {
		out[a.Key] = a.Value.GetStringValue()
	}
	return out
}

// values are the points by name, and by name and attribute of those that have several.
func values(r *metricspb.ResourceMetrics) map[string]float64 {
	out := map[string]float64{}
	for _, m := range r.ScopeMetrics[0].Metrics {
		points := m.GetGauge().GetDataPoints()
		if s := m.GetSum(); s != nil {
			points = s.DataPoints
		}
		for _, p := range points {
			name, a := m.Name, attributes(p.Attributes)
			if of := a["event"] + a["disk.io.direction"]; of != "" {
				name += " " + of
			}
			if out[name] = float64(p.GetAsInt()); p.GetAsInt() == 0 {
				out[name] = p.GetAsDouble()
			}
		}
	}
	return out
}

func number(v int64) *int64 { return &v }

func one(owner nodes.Owner) nodes.UsageOf {
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cores := int32(4)
	c := apigen.AgentContainerUsage{ID: "abc", Name: "box", StartedAt: at.Add(-time.Hour), At: at, CpuMs: number(2500),
		Memory: apigen.AgentMemoryUse{CurrentBytes: number(140), AnonBytes: number(100), FileBytes: number(40), InUseBytes: number(110), HighestAnonBytes: number(120),
			HighestInUseBytes: number(130), PeakBytes: number(180), Kills: 2, LimitHits: 3}}
	return nodes.UsageOf{Node: "alpha", Containers: []apigen.AgentContainerUsage{c}, Owners: []nodes.Owner{owner},
		Machine: &apigen.AgentMachineUsage{At: at, Cores: &cores, CpuMs: number(9000), MemoryBytes: number(800), UsedBytes: number(300)}}
}

func start(t *testing.T) (*store, *Exporter, *time.Time, *bytes.Buffer) {
	s := &store{}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	now, log := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC), &bytes.Buffer{}
	return s, &Exporter{Endpoint: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(log, nil))}, &now, log
}

func TestWhatIsSent(t *testing.T) {
	s, e, _, _ := start(t)
	if err := e.Send(context.Background(), one(nodes.Owner{Kind: nodes.OwnerWorkspace, ID: "ws-7"})); err != nil {
		t.Fatal(err)
	}
	if err := e.Send(context.Background(), one(nodes.Owner{Kind: nodes.OwnerDeployment, ID: "shop"})); err != nil {
		t.Fatal(err)
	}
	node, box := s.calls[0].ResourceMetrics[0], s.calls[0].ResourceMetrics[1]
	if a := attributes(node.Resource.Attributes); a["host.name"] != "alpha" || a["service.name"] != "" {
		t.Errorf("the node: %v", a)
	}
	if v := values(node); v["node.cpu.time"] != 9 || v["node.memory.used"] != 300 || v["node.cpu.cores"] != 4 {
		t.Errorf("the node: %v", v)
	}
	a := attributes(box.Resource.Attributes)
	if a["service.name"] != Unowned || a["qits.owner.kind"] != "workspace" || a["qits.owner.id"] != "ws-7" || a["container.id"] != "abc" || a["host.name"] != "alpha" {
		t.Errorf("%v", a)
	}
	if a := attributes(s.calls[1].ResourceMetrics[1].Resource.Attributes); a["service.name"] != "shop" || a["qits.owner.kind"] != "deployment" {
		t.Errorf("a deployment has its own name, as qits-system's figures do: %v", a)
	}
	got := values(box)
	for name, want := range map[string]float64{"container.memory.usage": 140, "container.memory.anon": 100, "container.memory.file": 40, "container.memory.in_use": 110,
		"container.memory.anon.highest": 120, "container.memory.in_use.highest": 130, "container.memory.peak": 180,
		"container.memory.events oom_kill": 2, "container.memory.events max": 3, "container.memory.events oom": 0, "container.cpu.time": 2.5} {
		if v, ok := got[name]; !ok || v != want {
			t.Errorf("%s: %v, not %v", name, v, want)
		}
	}
	for name := range got { // neither a limit that is none nor a disk that is not known is a 0
		if name == "container.memory.limit" || strings.HasPrefix(name, "container.disk") {
			t.Errorf("%s is sent", name)
		}
	}
}

// An older qits-observability refuses the names: that is said once, and not tried again with each report.
func TestAnOlderQitsObservability(t *testing.T) {
	s, e, now, log := start(t)
	s.refuse = 5
	for range 3 {
		if err := e.Send(context.Background(), one(nodes.Owner{Kind: "other", ID: "x"})); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.calls) != 1 || strings.Count(log.String(), "level=WARN") != 1 {
		t.Errorf("%d calls, log %s", len(s.calls), log)
	}
	*now = now.Add(refusedFor)
	s.refuse = 0
	if err := e.Send(context.Background(), one(nodes.Owner{Kind: "other", ID: "x"})); err != nil || len(s.calls) != 2 {
		t.Errorf("after the pause: %v, %d calls", err, len(s.calls))
	}
}

func TestAFailureIsTold(t *testing.T) {
	s, e, _, _ := start(t)
	s.status = http.StatusServiceUnavailable
	if err := e.Send(context.Background(), one(nodes.Owner{Kind: "other", ID: "x"})); err == nil {
		t.Error("no error")
	}
}
