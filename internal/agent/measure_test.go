package agent_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/resources"
)

// The agent measures its machine whether the control service answers or not, shows the values in its status, and the
// service has them once it answers again.
func TestTheAgentMeasuresWithoutTheService(t *testing.T) {
	p := newPlace(t, "laptop")
	laptop := p.box("laptop", "192.168.1.20", "198.51.100.1")
	laptop.join()
	laptop.measure = agent.Measure{
		Reader: &resources.Reader{Proc: "resources/testdata/proc", Statfs: func(_ string, st *unix.Statfs_t) error {
			*st = unix.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: 1000, Bfree: 400, Bavail: 350}
			return nil
		}, Cgroup: "resources/testdata/cgroup-container", Sysinfo: func(info *unix.Sysinfo_t) error {
			info.Loads[0] = 6 << 16
			return nil
		}},
		Often: 20 * time.Millisecond, Seldom: 50 * time.Millisecond, Send: 100 * time.Millisecond,
	}
	type answer struct {
		State  string
		Memory *struct{ TotalBytes int64 }
		Load   *struct {
			Average struct {
				OneMinute float64
				CPUs      int
				Of        string
			}
		}
		FileSystems             []struct{ MountPoint string }
		UnmeasurableMountPoints []string
	}
	read := func() (out answer) {
		var list []answer
		p.Must(t, "qits:agent", "GET", "/nodes/api/resources", nil, &list)
		return list[0]
	}

	p.down.Store(true)
	laptop.on()
	eventually(t, "the status shows the values", 10*time.Second, func() bool {
		s := laptop.status()
		return s.Resources != nil && s.Resources.Memory.TotalBytes == 16303136*1024 && s.Resources.CPU.Cores == 4 &&
			len(s.Resources.FileSystems) == 4 && slices.Equal(s.Hidden, []string{"/home"}) && !s.MeasuredAt.IsZero()
	})
	if got := read(); got.State != "missing" {
		t.Fatalf("the service has %+v", got)
	}
	p.down.Store(false)
	eventually(t, "the service has the values", 10*time.Second, func() bool {
		got := read()
		return got.State == "current" && got.Memory.TotalBytes == 16303136*1024 && len(got.FileSystems) == 4 &&
			got.Load != nil && got.Load.Average.OneMinute == 6 && got.Load.Average.CPUs == 6 && got.Load.Average.Of == "host" &&
			slices.Equal(got.UnmeasurableMountPoints, []string{"/home"})
	})
	time.Sleep(200 * time.Millisecond) // several more measurements of the file systems
	if n := strings.Count(laptop.log.String(), "covered by another mount"); n != 1 {
		t.Errorf("the hidden file system is logged %d times\n%s", n, laptop.log)
	}
	if strings.Contains(laptop.log.String(), "level=WARN msg=\"the measured") || strings.Contains(laptop.log.String(), "level=ERROR msg=\"the measured") {
		t.Errorf("a failure to send is logged loudly\n%s", laptop.log)
	}
}
