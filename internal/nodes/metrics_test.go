package nodes_test

import (
	"context"
	"math"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestSelectStorageFileSystem(t *testing.T) {
	const gib = int64(1) << 30
	cases := []struct {
		name      string
		fss       []apigen.FileSystemUsage
		wantOK    bool
		wantUsed  int64
		wantFree  int64
		wantTotal int64
	}{
		{
			name: "ignores boot efi and picks root",
			fss: []apigen.FileSystemUsage{
				{MountPoint: "/boot/efi", SizeBytes: 535 << 20, UsedBytes: 500 << 20, AvailableBytes: 35 << 20},
				{MountPoint: "/", SizeBytes: 200 * gib, UsedBytes: 80 * gib, AvailableBytes: 110 * gib},
			},
			wantOK: true, wantUsed: 80 * gib, wantFree: 120 * gib, wantTotal: 200 * gib,
		},
		{
			name: "prefers exact /var/lib/docker over /var/lib and /",
			fss: []apigen.FileSystemUsage{
				{MountPoint: "/", SizeBytes: 50 * gib, UsedBytes: 40 * gib, AvailableBytes: 10 * gib},
				{MountPoint: "/var/lib", SizeBytes: 100 * gib, UsedBytes: 20 * gib, AvailableBytes: 80 * gib},
				{MountPoint: "/var/lib/docker", SizeBytes: 500 * gib, UsedBytes: 100 * gib, AvailableBytes: 380 * gib},
				{MountPoint: "/var/lib/docker-extra", SizeBytes: 10 * gib, UsedBytes: 9 * gib, AvailableBytes: 1 * gib},
			},
			wantOK: true, wantUsed: 100 * gib, wantFree: 400 * gib, wantTotal: 500 * gib,
		},
		{
			name: "ignores non-boundary prefix /var/lib/dock",
			fss: []apigen.FileSystemUsage{
				{MountPoint: "/var/lib/dock", SizeBytes: 10 * gib, UsedBytes: 9 * gib, AvailableBytes: 1 * gib},
				{MountPoint: "/var", SizeBytes: 300 * gib, UsedBytes: 150 * gib, AvailableBytes: 150 * gib},
			},
			wantOK: true, wantUsed: 150 * gib, wantFree: 150 * gib, wantTotal: 300 * gib,
		},
		{
			name: "ignores zero-size mount",
			fss: []apigen.FileSystemUsage{
				{MountPoint: "/var/lib/docker", SizeBytes: 0, UsedBytes: 0, AvailableBytes: 0},
				{MountPoint: "/", SizeBytes: 100 * gib, UsedBytes: 25 * gib, AvailableBytes: 75 * gib},
			},
			wantOK: true, wantUsed: 25 * gib, wantFree: 75 * gib, wantTotal: 100 * gib,
		},
		{
			name: "clamps usedBytes above sizeBytes",
			fss: []apigen.FileSystemUsage{
				{MountPoint: "/", SizeBytes: 100 * gib, UsedBytes: 120 * gib, AvailableBytes: 0},
			},
			wantOK: true, wantUsed: 100 * gib, wantFree: 0, wantTotal: 100 * gib,
		},
		{
			name: "no matching mount",
			fss: []apigen.FileSystemUsage{
				{MountPoint: "/boot/efi", SizeBytes: 535 << 20, UsedBytes: 10 << 20, AvailableBytes: 525 << 20},
			},
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := nodes.SelectStorageFileSystem(tc.fss)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if got.UsedBytes != tc.wantUsed || got.FreeBytes != tc.wantFree || got.TotalBytes != tc.wantTotal {
				t.Errorf("got %+v, want used=%d free=%d total=%d", got, tc.wantUsed, tc.wantFree, tc.wantTotal)
			}
			wantRatio := float64(tc.wantFree) / float64(tc.wantTotal)
			if math.Abs(got.FreeRatio-wantRatio) > 1e-12 {
				t.Errorf("ratio = %v, want %v", got.FreeRatio, wantRatio)
			}
		})
	}
}

type collectedMetrics struct {
	int64Vals   map[string]map[string]int64
	float64Vals map[string]map[string]float64
	minInt64    map[string]int64
	minFloat64  map[string]float64
}

func collectNodeMetrics(t *testing.T, n *nodes.Nodes, now time.Time) collectedMetrics {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(context.Background())
	reg, err := n.RegisterMetrics(provider.Meter("nodes-control/nodes"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Unregister()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	out := collectedMetrics{
		int64Vals:   map[string]map[string]int64{},
		float64Vals: map[string]map[string]float64{},
		minInt64:    map[string]int64{},
		minFloat64:  map[string]float64{},
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					if dp.Attributes.Len() == 0 {
						out.minInt64[m.Name] = dp.Value
						continue
					}
					name, _ := dp.Attributes.Value(attribute.Key(nodes.AttrNodeName))
					if out.int64Vals[m.Name] == nil {
						out.int64Vals[m.Name] = map[string]int64{}
					}
					out.int64Vals[m.Name][name.AsString()] = dp.Value
				}
			case metricdata.Gauge[float64]:
				for _, dp := range data.DataPoints {
					if dp.Attributes.Len() == 0 {
						out.minFloat64[m.Name] = dp.Value
						continue
					}
					name, _ := dp.Attributes.Value(attribute.Key(nodes.AttrNodeName))
					if out.float64Vals[m.Name] == nil {
						out.float64Vals[m.Name] = map[string]float64{}
					}
					out.float64Vals[m.Name][name.AsString()] = dp.Value
				}
			}
		}
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func TestRegisterMetricsAndFreshnessAndFallback(t *testing.T) {
	const gib = int64(1) << 30
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	e.Join(t, "alpha", "alpha")
	e.Join(t, "beta", "beta")

	authAgent := func(nodeIdx int, signer string) nodes.Agent {
		t.Helper()
		a, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, signer, e.Claims(testkit.ID(nodeIdx))), func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	// alpha reports full load + PSI + /var/lib/docker mount (ignoring tiny /boot/efi).
	alphaRes := apigen.AgentResources{
		Memory: apigen.MemoryUsage{TotalBytes: 16 * gib, UsedBytes: 4 * gib, AvailableBytes: 12 * gib},
		Cpu:    apigen.CpuUsage{Cores: 8, BusyPercent: ptr(99.0)}, // superseded by load.busy.percent
		Load: &apigen.MachineLoad{
			Seconds: ptr(int32(30)),
			Average: &apigen.MachineLoadAverage{OneMinute: 3.5, Cpus: ptr(int32(8)), Of: apigen.LoadOfHost},
			Busy:    &apigen.MachineLoadBusy{Percent: 25.0, Cpus: 8, Of: apigen.LoadOfHost},
			Waiting: &apigen.MachineLoadWaiting{CpuPercent: ptr(1.5), IoPercent: ptr(10.0), AllIoPercent: ptr(5.0), Of: apigen.LoadOfHost},
		},
		FileSystems: []apigen.FileSystemUsage{
			{MountPoint: "/boot/efi", SizeBytes: 500 << 20, UsedBytes: 490 << 20, AvailableBytes: 10 << 20},
			{MountPoint: "/", SizeBytes: 50 * gib, UsedBytes: 45 * gib, AvailableBytes: 5 * gib},
			{MountPoint: "/var/lib/docker", SizeBytes: 200 * gib, UsedBytes: 100 * gib, AvailableBytes: 95 * gib},
		},
		UnmeasurableMountPoints: []string{},
	}
	if err := e.Nodes.PutResources(t.Context(), authAgent(1, "alpha"), alphaRes); err != nil {
		t.Fatal(err)
	}

	// beta reports without load (falls back to cpu.busyPercent) and has less free disk.
	betaRes := apigen.AgentResources{
		Memory: apigen.MemoryUsage{TotalBytes: 8 * gib, UsedBytes: 6 * gib, AvailableBytes: 2 * gib},
		Cpu:    apigen.CpuUsage{Cores: 4, BusyPercent: ptr(40.0)},
		FileSystems: []apigen.FileSystemUsage{
			{MountPoint: "/", SizeBytes: 100 * gib, UsedBytes: 90 * gib, AvailableBytes: 10 * gib},
		},
		UnmeasurableMountPoints: []string{},
	}
	if err := e.Nodes.PutResources(t.Context(), authAgent(2, "beta"), betaRes); err != nil {
		t.Fatal(err)
	}

	// Collect from a second replica that has no in-memory cache (proves DB read works across replicas).
	replica := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log})
	got := collectNodeMetrics(t, replica, e.Clock.Now())

	if got.int64Vals[nodes.MetricStorageFree]["alpha"] != 100*gib {
		t.Errorf("alpha free = %d, want %d", got.int64Vals[nodes.MetricStorageFree]["alpha"], 100*gib)
	}
	if got.int64Vals[nodes.MetricStorageUsed]["alpha"] != 100*gib {
		t.Errorf("alpha used = %d, want %d", got.int64Vals[nodes.MetricStorageUsed]["alpha"], 100*gib)
	}
	if got.int64Vals[nodes.MetricStorageTotal]["alpha"] != 200*gib {
		t.Errorf("alpha total = %d, want %d", got.int64Vals[nodes.MetricStorageTotal]["alpha"], 200*gib)
	}
	if math.Abs(got.float64Vals[nodes.MetricStorageFreeRatio]["alpha"]-0.5) > 1e-12 {
		t.Errorf("alpha free ratio = %v, want 0.5", got.float64Vals[nodes.MetricStorageFreeRatio]["alpha"])
	}
	if got.minInt64[nodes.MetricStorageFreeMin] != 10*gib {
		t.Errorf("min free = %d, want %d", got.minInt64[nodes.MetricStorageFreeMin], 10*gib)
	}
	if math.Abs(got.minFloat64[nodes.MetricStorageFreeRatioMin]-0.1) > 1e-12 {
		t.Errorf("min free ratio = %v, want 0.1", got.minFloat64[nodes.MetricStorageFreeRatioMin])
	}

	// CPU / load / PSI
	if got.float64Vals[nodes.MetricCPULoad]["alpha"] != 3.5 {
		t.Errorf("alpha load = %v, want 3.5", got.float64Vals[nodes.MetricCPULoad]["alpha"])
	}
	if got.int64Vals[nodes.MetricCPUCount]["alpha"] != 8 {
		t.Errorf("alpha cores = %d, want 8", got.int64Vals[nodes.MetricCPUCount]["alpha"])
	}
	if math.Abs(got.float64Vals[nodes.MetricCPUUseRatio]["alpha"]-0.25) > 1e-12 {
		t.Errorf("alpha cpu use = %v, want 0.25", got.float64Vals[nodes.MetricCPUUseRatio]["alpha"])
	}
	if math.Abs(got.float64Vals[nodes.MetricCPUUseRatio]["beta"]-0.40) > 1e-12 {
		t.Errorf("beta cpu use fallback = %v, want 0.40", got.float64Vals[nodes.MetricCPUUseRatio]["beta"])
	}
	if math.Abs(got.float64Vals[nodes.MetricCPUPressureSomeRatio]["alpha"]-0.015) > 1e-12 {
		t.Errorf("alpha cpu psi = %v, want 0.015", got.float64Vals[nodes.MetricCPUPressureSomeRatio]["alpha"])
	}
	if math.Abs(got.float64Vals[nodes.MetricIOPressureFullRatio]["alpha"]-0.05) > 1e-12 {
		t.Errorf("alpha io psi = %v, want 0.05", got.float64Vals[nodes.MetricIOPressureFullRatio]["alpha"])
	}

	// Memory
	if got.int64Vals[nodes.MetricMemoryTotal]["alpha"] != 16*gib || got.int64Vals[nodes.MetricMemoryUsed]["alpha"] != 4*gib || got.int64Vals[nodes.MetricMemoryAvailable]["alpha"] != 12*gib {
		t.Errorf("alpha memory wrong: total=%d used=%d avail=%d", got.int64Vals[nodes.MetricMemoryTotal]["alpha"], got.int64Vals[nodes.MetricMemoryUsed]["alpha"], got.int64Vals[nodes.MetricMemoryAvailable]["alpha"])
	}
	if math.Abs(got.float64Vals[nodes.MetricMemoryAvailableRatio]["alpha"]-0.75) > 1e-12 {
		t.Errorf("alpha mem avail ratio = %v, want 0.75", got.float64Vals[nodes.MetricMemoryAvailableRatio]["alpha"])
	}

	// Freshness cutoff: at exactly 1m still present; at 1m + 1ms dropped out.
	if m := collectNodeMetrics(t, replica, e.Clock.Now().Add(time.Minute)); len(m.int64Vals[nodes.MetricStorageFree]) != 2 {
		t.Errorf("at 1m: got %d nodes, want 2", len(m.int64Vals[nodes.MetricStorageFree]))
	}
	stale := collectNodeMetrics(t, replica, e.Clock.Now().Add(time.Minute+time.Millisecond))
	if len(stale.int64Vals[nodes.MetricStorageFree]) != 0 || len(stale.minInt64) != 0 {
		t.Errorf("after 1m: expected no gauges, got %+v", stale)
	}

	// In-memory fallback when DB is unavailable: close a dedicated pool after PutResources fails.
	closedPool := testkit.OpenDB(t)
	closedPool.Close()
	degraded := nodes.New(&nodes.Nodes{Pool: closedPool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log})
	// Authenticate against the live DB first, then send PutResources to degraded (simulates DB going read-only/down).
	agentAlpha := authAgent(1, "alpha")
	if err := degraded.PutResources(t.Context(), agentAlpha, alphaRes); err == nil {
		t.Fatal("expected PutResources error on closed pool")
	}
	fallback := collectNodeMetrics(t, degraded, e.Clock.Now())
	if fallback.int64Vals[nodes.MetricStorageFree]["alpha"] != 100*gib {
		t.Errorf("fallback free = %d, want %d", fallback.int64Vals[nodes.MetricStorageFree]["alpha"], 100*gib)
	}
	if fallback.minInt64[nodes.MetricStorageFreeMin] != 100*gib {
		t.Errorf("fallback min free = %d, want %d", fallback.minInt64[nodes.MetricStorageFreeMin], 100*gib)
	}
}
