package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// box is a machine whose files a test writes.
type box struct {
	*Reader
	t            *testing.T
	proc, cgroup string
	now          time.Time
	idle, busy   int
}

func newBox(t *testing.T) *box {
	b := &box{t: t, proc: t.TempDir(), cgroup: t.TempDir(), now: time.Unix(1000, 0)}
	b.Reader = &Reader{Proc: b.proc, Cgroup: b.cgroup, Present: filepath.Join(b.proc, "present"), Now: func() time.Time { return b.now }, Sysinfo: func(info *unix.Sysinfo_t) error {
		info.Loads = [3]uint64{1553203, 1 << 16, 0} // 23.7 in units of 1/65536
		return nil
	}}
	b.file(b.proc, "interrupts", "     CPU0  CPU1  CPU2  CPU10\n  0:  1  2  3  4  IO-APIC  2-edge  timer\n")
	return b
}

func (b *box) file(dir, name, text string) {
	b.t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

// v2 makes a tree of cgroup v2, whose top is the real root or that of a container.
func (b *box) v2(container bool) {
	b.file(b.cgroup, "cgroup.controllers", "cpu io memory\n")
	if container {
		b.file(b.cgroup, "cgroup.events", "populated 1\nfrozen 0\n")
	}
}

func (b *box) waits(dir, name string, some, full int) {
	b.file(dir, name, fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", some, full))
}

// after lets that many seconds pass, in which the processors were busy for so many percent, and has the load as JSON.
func (b *box) after(seconds, percent int) string {
	b.t.Helper()
	b.now = b.now.Add(time.Duration(seconds) * time.Second)
	b.busy += seconds * percent
	b.idle += seconds * (100 - percent)
	stat(b.t, b.proc, fmt.Sprintf("%d 0 0 %d 0 0 0 0 0 0", b.busy, b.idle))
	if _, err := b.CPU(); err != nil {
		b.t.Fatal(err)
	}
	raw, err := json.Marshal(b.Load())
	if err != nil {
		b.t.Fatal(err)
	}
	return string(raw)
}

func (b *box) want(got, want string) {
	b.t.Helper()
	if got != want {
		b.t.Errorf("got  %s\nwant %s", got, want)
	}
}

const none = `{"seconds":null,"average":{"oneMinute":23.7,"cpus":4,"of":"machine"},"busy":null,"waiting":null}`

func TestLoadOfAMachine(t *testing.T) {
	b := newBox(t)
	b.v2(false)
	b.waits(b.cgroup, "cpu.pressure", 5_000_000, 0)
	b.waits(b.cgroup, "io.pressure", 7_000_000, 6_000_000)
	b.want(b.after(1, 100), none) // one sample has no share

	b.waits(b.cgroup, "cpu.pressure", 5_050_000, 0)
	b.waits(b.cgroup, "io.pressure", 11_670_000, 9_000_000)
	b.want(b.after(5, 17), `{"seconds":5,"average":{"oneMinute":23.7,"cpus":4,"of":"machine"},"busy":{"percent":17,"cpus":2,"of":"machine"},`+
		`"waiting":{"cpuPercent":1,"ioPercent":93.4,"allIoPercent":60,"of":"machine"}}`)

	// The average is over half a minute, and what is older does not count.
	for range 5 {
		b.after(5, 17)
	}
	got := b.after(5, 77)
	b.want(got, `{"seconds":30,"average":{"oneMinute":23.7,"cpus":4,"of":"machine"},"busy":{"percent":27,"cpus":2,"of":"machine"},`+
		`"waiting":{"cpuPercent":0,"ioPercent":0,"allIoPercent":0,"of":"machine"}}`)
	if len(b.samples) != 7 {
		t.Errorf("%d samples are kept", len(b.samples))
	}

	// After a long gap nothing is averaged over it.
	b.want(b.after(600, 50), none)
}

func TestLoadOfAContainer(t *testing.T) {
	b := newBox(t)
	b.v2(true)
	for _, what := range []string{"cpu", "io"} { // of the host: not to be taken
		b.waits(b.proc, "pressure/"+what, 1, 1)
		b.waits(b.cgroup, what+".pressure", 0, 0)
	}
	b.after(1, 0)
	b.waits(b.cgroup, "io.pressure", 5_000_000, 2_500_000)
	b.want(b.after(10, 20), `{"seconds":10,"average":{"oneMinute":23.7,"cpus":4,"of":"host"},"busy":{"percent":20,"cpus":2,"of":"host"},`+
		`"waiting":{"cpuPercent":0,"ioPercent":50,"allIoPercent":25,"of":"container"}}`)

	// Without files of its own, those of the host are taken, and said to be. Never a share between the two.
	for _, what := range []string{"cpu", "io"} {
		if err := os.Remove(filepath.Join(b.cgroup, what+".pressure")); err != nil {
			t.Fatal(err)
		}
	}
	b.want(b.after(10, 20), `{"seconds":20,"average":{"oneMinute":23.7,"cpus":4,"of":"host"},"busy":{"percent":20,"cpus":2,"of":"host"},"waiting":null}`)
	b.after(31, 20)
	b.waits(b.proc, "pressure/io", 1_000_001, 1)
	b.want(b.after(10, 20), `{"seconds":10,"average":{"oneMinute":23.7,"cpus":4,"of":"host"},"busy":{"percent":20,"cpus":2,"of":"host"},`+
		`"waiting":{"cpuPercent":0,"ioPercent":10,"allIoPercent":0,"of":"host"}}`)
}

// What a machine cannot tell is null, and never 0.
func TestLoadThatIsNotKnown(t *testing.T) {
	b := newBox(t)
	b.after(1, 0)
	b.want(b.after(10, 20), `{"seconds":10,"average":{"oneMinute":23.7,"cpus":4,"of":"unknown"},"busy":{"percent":20,"cpus":2,"of":"unknown"},"waiting":null}`)

	// A kernel before 5.13 has no "full" for the processors, and a broken line counts for nothing.
	b = newBox(t)
	b.v2(false)
	b.file(b.cgroup, "cpu.pressure", "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	b.file(b.cgroup, "io.pressure", "some avg10=0.00\nfull total=x\n\n")
	b.after(1, 0)
	b.want(b.after(10, 20), `{"seconds":10,"average":{"oneMinute":23.7,"cpus":4,"of":"machine"},"busy":{"percent":20,"cpus":2,"of":"machine"},`+
		`"waiting":{"cpuPercent":0,"ioPercent":null,"allIoPercent":null,"of":"machine"}}`)

	// The processors of the load: without /proc/interrupts those of /proc/stat on a machine, and those that are present on a host.
	b.Sysinfo = func(*unix.Sysinfo_t) error { return errors.New("not permitted") }
	b.want(b.after(100, 0), `{"seconds":null,"average":null,"busy":null,"waiting":null}`)
	for _, c := range []struct {
		container     bool
		present, want string
	}{
		{false, "0-15\n", `{"oneMinute":0,"cpus":2,"of":"machine"}`},
		{true, "0-3,8,10-11\n", `{"oneMinute":0,"cpus":7,"of":"host"}`},
		{true, "odd\n", `{"oneMinute":0,"cpus":null,"of":"host"}`},
	} {
		b = newBox(t)
		b.v2(c.container)
		b.file(b.proc, "present", c.present)
		b.Sysinfo = func(*unix.Sysinfo_t) error { return nil }
		if err := os.Remove(filepath.Join(b.proc, "interrupts")); err != nil {
			t.Fatal(err)
		}
		b.want(b.after(1, 0), `{"seconds":null,"average":`+c.want+`,"busy":null,"waiting":null}`)
	}
}

// Counters that go back give no share, and many samples do not pile up.
func TestLoadOfOddSamples(t *testing.T) {
	b := newBox(t)
	b.v2(false)
	b.waits(b.cgroup, "io.pressure", 9_000_000, 0)
	b.after(1, 0)
	b.waits(b.cgroup, "io.pressure", 1_000_000, 0)
	b.after(10, 0)
	if l := b.Load(); l.Waiting == nil || l.Waiting.IOPercent != nil || l.Waiting.AllIOPercent == nil {
		t.Errorf("a total that went back: %+v", l.Waiting)
	}
	for range 100 {
		b.now = b.now.Add(10 * time.Millisecond)
		b.Load()
	}
	if len(b.samples) > loadSamples {
		t.Errorf("%d samples", len(b.samples))
	}
}

// The machine that runs the test: every Linux has a load average.
func TestLoadOfThisMachine(t *testing.T) {
	r := &Reader{}
	if _, err := r.CPU(); err != nil {
		t.Fatal(err)
	}
	l := r.Load()
	if l.Average == nil || l.Average.CPUs == nil || *l.Average.CPUs < 1 || l.Seconds != nil {
		t.Errorf("%+v", l)
	}
	raw, _ := json.Marshal(l)
	t.Logf("%s", raw)
}

func BenchmarkLoad(b *testing.B) {
	r := &Reader{}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.CPU(); err != nil {
			b.Fatal(err)
		}
		r.Load()
	}
}
