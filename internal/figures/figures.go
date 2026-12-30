// Package figures passes on what containers use to qits-observability, as metrics (nodes-146): one resource for each container, and one for the machine.
//
// The names and attributes are those of qits-system's sampler, and qits-observability tells the two apart by the token. It takes from this service, under
// the name of any other one, only container.memory.*, container.cpu.time and container.disk.io.
package figures

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
)

const (
	// Unowned is the service.name of a container that is no deployment's. A qits-observability from before nodes-146 refuses it, as it does every other name, so
	// that nothing of these containers is taken for this service's own memory.
	Unowned = "nodes-containers"
	// perRequest is how many containers go at once, about 3 KB each.
	perRequest = 200
	// refusedFor is the pause after qits-observability refused the names: it is an older one.
	refusedFor = 10 * time.Minute
)

// Exporter sends the figures.
type Exporter struct {
	Endpoint string // without /v1/metrics
	Tokens   telemetry.TokenSource
	HTTP     *http.Client
	Now      func() time.Time
	Log      *slog.Logger

	mu     sync.Mutex
	paused time.Time
}

// New is the exporter to where the service's own telemetry goes; nil when that is nowhere.
func New(tokens telemetry.TokenSource, log *slog.Logger) *Exporter {
	endpoint := telemetry.Endpoint()
	if endpoint == "" {
		return nil
	}
	// A redirect could take the token elsewhere. The limit is below that of the agent's call.
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Exporter{Endpoint: endpoint, Tokens: tokens, HTTP: client, Now: time.Now, Log: log}
}

// Send passes on the figures of a node. After an error they are to be sent again. What an older qits-observability refuses is lost, and no error.
func (e *Exporter) Send(ctx context.Context, u nodes.UsageOf) error {
	e.mu.Lock()
	paused := e.Now().Before(e.paused)
	e.mu.Unlock()
	if paused {
		return nil
	}
	var all []*metricspb.ResourceMetrics
	if u.Machine != nil {
		all = append(all, machine(u))
	}
	for i := range u.Containers {
		all = append(all, container(u, u.Containers[i], u.Owners[i]))
	}
	for len(all) > 0 {
		n := min(len(all), perRequest)
		if err := e.post(ctx, &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: all[:n]}); err != nil {
			return err
		}
		all = all[n:]
	}
	return nil
}

func (e *Exporter) post(ctx context.Context, body *colmetricspb.ExportMetricsServiceRequest) error {
	raw, err := proto.Marshal(body)
	if err != nil {
		return err
	}
	to, err := url.Parse(e.Endpoint + "/v1/metrics")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to.String(), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	if e.Tokens != nil && telemetry.BearerAllowed(to, "", nil) {
		token, err := e.Tokens.Token(ctx)
		if err != nil {
			return fmt.Errorf("no token for qits-observability: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := e.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("qits-observability answered %d", res.StatusCode)
	}
	var said colmetricspb.ExportMetricsServiceResponse
	if err := proto.Unmarshal(answer, &said); err != nil {
		return errors.New("the answer of qits-observability cannot be read")
	}
	if refused := said.GetPartialSuccess(); refused.GetRejectedDataPoints() > 0 {
		e.mu.Lock()
		e.paused = e.Now().Add(refusedFor)
		e.mu.Unlock()
		e.Log.WarnContext(ctx, "qits-observability refuses what containers use; it is probably from before nodes-146. The next try is in 10 minutes",
			"refused", refused.GetRejectedDataPoints(), "answer", refused.GetErrorMessage())
	}
	return nil
}

func text(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

// metrics are those of one resource, all of one moment.
type metrics struct {
	at, since uint64
	attrs     []*commonpb.KeyValue // of each point
	list      []*metricspb.Metric
}

func (m *metrics) point(more ...*commonpb.KeyValue) *metricspb.NumberDataPoint {
	return &metricspb.NumberDataPoint{TimeUnixNano: m.at, Attributes: append(more, m.attrs...)}
}

func (m *metrics) gauge(name, unit string, v *int64) {
	if v == nil {
		return
	}
	p := m.point()
	p.Value = &metricspb.NumberDataPoint_AsInt{AsInt: *v}
	m.list = append(m.list, &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{p}}}})
}

// total is a counter with one point for each value of the attribute; one of nil is left out.
func (m *metrics) total(name, unit, attribute string, values map[string]*int64) {
	var points []*metricspb.NumberDataPoint
	for _, of := range []string{"max", "oom", "oom_kill", "read", "write"} {
		if v := values[of]; v != nil {
			p := m.point(text(attribute, of))
			p.StartTimeUnixNano, p.Value = m.since, &metricspb.NumberDataPoint_AsInt{AsInt: *v}
			points = append(points, p)
		}
	}
	m.sum(name, unit, points)
}

func (m *metrics) seconds(name string, ms *int64) {
	if ms == nil {
		return
	}
	p := m.point()
	p.StartTimeUnixNano, p.Value = m.since, &metricspb.NumberDataPoint_AsDouble{AsDouble: float64(*ms) / 1000}
	m.sum(name, "s", []*metricspb.NumberDataPoint{p})
}

func (m *metrics) sum(name, unit string, points []*metricspb.NumberDataPoint) {
	if len(points) > 0 {
		m.list = append(m.list, &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{DataPoints: points,
			AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE, IsMonotonic: true}}})
	}
}

func (m *metrics) of(attrs []*commonpb.KeyValue) *metricspb.ResourceMetrics {
	return &metricspb.ResourceMetrics{Resource: &resourcepb.Resource{Attributes: attrs},
		ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: &commonpb.InstrumentationScope{Name: "nodes-control/usage"}, Metrics: m.list}}}
}

func nanos(t time.Time) uint64 { return uint64(max(t.UnixNano(), 0)) }

func container(u nodes.UsageOf, c apigen.AgentContainerUsage, owner nodes.Owner) *metricspb.ResourceMetrics {
	name, state := Unowned, "running"
	if owner.Kind == nodes.OwnerDeployment {
		name = owner.ID
	}
	if c.EndedAt != nil {
		state = "exited"
	}
	attrs := []*commonpb.KeyValue{text("service.name", name), text("container.id", c.ID), text("container.name", c.Name), text("container.state", state),
		text("host.name", u.Node), text("qits.owner.kind", owner.Kind), text("qits.owner.id", owner.ID)}
	for _, a := range []struct {
		key   string
		value *string
	}{{"service.version", c.Version}, {"deployment.environment.name", c.Environment}, {"service.instance.id", c.Instance}} {
		if a.value != nil {
			attrs = append(attrs, text(a.key, *a.value))
		}
	}
	since := c.StartedAt
	if since.IsZero() || since.After(c.At) {
		since = c.At
	}
	m := &metrics{at: nanos(c.At), since: nanos(since), attrs: []*commonpb.KeyValue{text("container.state", state)}}
	use := c.Memory
	m.gauge("container.memory.usage", "By", use.CurrentBytes)
	m.gauge("container.memory.peak", "By", use.PeakBytes)
	m.gauge("container.memory.limit", "By", use.LimitBytes)
	m.gauge("container.memory.anon", "By", use.AnonBytes)
	m.gauge("container.memory.file", "By", use.FileBytes)
	m.gauge("container.memory.in_use", "By", use.InUseBytes)
	m.gauge("container.memory.anon.highest", "By", use.HighestAnonBytes)
	m.gauge("container.memory.in_use.highest", "By", use.HighestInUseBytes)
	m.total("container.memory.events", "{event}", "event", map[string]*int64{"max": &use.LimitHits, "oom": &use.OutOfMemoryEvents, "oom_kill": &use.Kills})
	m.seconds("container.cpu.time", c.CpuMs)
	if c.Disk != nil {
		m.total("container.disk.io", "By", "disk.io.direction", map[string]*int64{"read": &c.Disk.ReadBytes, "write": &c.Disk.WriteBytes})
	}
	return m.of(attrs)
}

// machine has no service.name: qits-observability gives it that of the sender, whose own figures these are.
func machine(u nodes.UsageOf) *metricspb.ResourceMetrics {
	n := u.Machine
	m := &metrics{at: nanos(n.At), since: nanos(n.At), attrs: []*commonpb.KeyValue{text("node", u.Node)}}
	if n.Cores != nil {
		cores := int64(*n.Cores)
		m.gauge("node.cpu.cores", "{cpu}", &cores)
	}
	m.seconds("node.cpu.time", n.CpuMs)
	m.gauge("node.memory.total", "By", n.MemoryBytes)
	m.gauge("node.memory.used", "By", n.UsedBytes)
	m.total("node.disk.io", "By", "disk.io.direction", map[string]*int64{"read": n.ReadBytes, "write": n.WriteBytes})
	return m.of([]*commonpb.KeyValue{text("host.name", u.Node)})
}
