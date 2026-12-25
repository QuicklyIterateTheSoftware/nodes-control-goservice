package resources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func TestMemory(t *testing.T) {
	got, err := (&Reader{Proc: "testdata/proc"}).Memory()
	if err != nil {
		t.Fatal(err)
	}
	want := control.Memory{TotalBytes: 16303136 * 1024, AvailableBytes: 10987660 * 1024, UsedBytes: (16303136 - 10987660) * 1024}
	if got != want {
		t.Errorf("%+v, want %+v", got, want)
	}

	// A kernel before 3.14 has no MemAvailable.
	if got, err := parseMeminfo([]byte("MemTotal: 1000 kB\nMemFree: 250 kB\n")); err != nil || got.AvailableBytes != 250*1024 || got.UsedBytes != 750*1024 {
		t.Errorf("without MemAvailable: %+v %v", got, err)
	}
	if _, err := parseMeminfo([]byte("MemFree: 250 kB\n")); err == nil {
		t.Error("no MemTotal, and no error")
	}
}

// stat writes /proc/stat with the "cpu" line given and two cores.
func stat(t *testing.T, dir, cpu string) {
	t.Helper()
	raw := "cpu  " + cpu + "\ncpu0 1 0 0 0 0 0 0 0 0 0\ncpu1 1 0 0 0 0 0 0 0 0 0\nintr 1 2\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCPU(t *testing.T) {
	r := &Reader{Proc: "testdata/proc"}
	first, err := r.CPU()
	if err != nil {
		t.Fatal(err)
	}
	if first.Cores != 4 || first.BusyPercent != nil {
		t.Fatalf("the first sample: %d cores, busy %v", first.Cores, first.BusyPercent)
	}

	dir := t.TempDir()
	r = &Reader{Proc: dir}
	// user nice system idle iowait irq softirq steal guest guest_nice
	stat(t, dir, "100 0 100 700 100 0 0 0 50 0")
	if _, err := r.CPU(); err != nil {
		t.Fatal(err)
	}
	// 1000 jiffies more, of which 600 idle and 100 waiting for I/O; guest is in user already.
	stat(t, dir, "300 0 200 1300 200 0 0 0 150 0")
	got, err := r.CPU()
	if err != nil {
		t.Fatal(err)
	}
	if got.Cores != 2 || got.BusyPercent == nil || *got.BusyPercent != 30 {
		t.Fatalf("%d cores, busy %v", got.Cores, got.BusyPercent)
	}
	// One decimal.
	stat(t, dir, "301 0 200 1301 201 0 0 0 150 0")
	if got, _ = r.CPU(); *got.BusyPercent != 33.3 {
		t.Errorf("busy %v, want 33.3", *got.BusyPercent)
	}
	// No time has passed: the last share stays.
	if got, _ = r.CPU(); got.BusyPercent == nil || *got.BusyPercent != 33.3 {
		t.Errorf("busy %v after no time", got.BusyPercent)
	}
	stat(t, dir, "")
	if _, err := r.CPU(); err == nil {
		t.Error("a stat without numbers, and no error")
	}
}

// statfs answers for each mount point what blocks says, in units of 4096 bytes; failing ones fail.
func statfs(blocks map[string][3]uint64, failing ...string) func(string, *unix.Statfs_t) error {
	return func(path string, st *unix.Statfs_t) error {
		if slices.Contains(failing, path) {
			return errors.New("permission denied")
		}
		b, ok := blocks[path]
		if !ok {
			return errors.New("not asked for: " + path)
		}
		*st = unix.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: b[0], Bfree: b[1], Bavail: b[2]}
		return nil
	}
}

func TestStorage(t *testing.T) {
	r := &Reader{Proc: "testdata/proc", Statfs: statfs(map[string][3]uint64{
		"/": {1000, 400, 350}, "/boot/efi": {100, 90, 90}, "/mnt/backup disk": {5000, 5000, 5000}, "/srv/data": {200, 50, 50},
	})}
	got, err := r.Storage()
	if err != nil {
		t.Fatal(err)
	}
	// The root is read-only by its mount (ProtectSystem=strict) and writable by its super block. Its bind mounts count
	// once, by the shortest mount point. tmpfs, overlay, squashfs, devtmpfs and a read-only super block do not count.
	// /home has a cover over it, as ProtectHome=yes makes it.
	want := []control.FileSystem{
		{MountPoint: "/", SizeBytes: 1000 * 4096, UsedBytes: 600 * 4096, AvailableBytes: 350 * 4096},
		{MountPoint: "/boot/efi", SizeBytes: 100 * 4096, UsedBytes: 10 * 4096, AvailableBytes: 90 * 4096},
		{MountPoint: "/mnt/backup disk", SizeBytes: 5000 * 4096, UsedBytes: 0, AvailableBytes: 5000 * 4096},
		{MountPoint: "/srv/data", SizeBytes: 200 * 4096, UsedBytes: 150 * 4096, AvailableBytes: 50 * 4096},
	}
	if !reflect.DeepEqual(got.FileSystems, want) {
		t.Errorf("measured\n%+v, want\n%+v", got.FileSystems, want)
	}
	if !slices.Equal(got.Hidden, []string{"/home"}) || len(got.Failed) != 0 || !slices.Equal(got.Unmeasurable(), []string{"/home"}) {
		t.Errorf("hidden %q, failed %v", got.Hidden, got.Failed)
	}

	r.Statfs = statfs(map[string][3]uint64{"/": {1, 1, 1}, "/mnt/backup disk": {1, 1, 1}, "/srv/data": {1, 1, 1}}, "/boot/efi")
	if got, err = r.Storage(); err != nil {
		t.Fatal(err)
	}
	if len(got.FileSystems) != 3 || got.Failed["/boot/efi"] == nil || !slices.Equal(got.Unmeasurable(), []string{"/boot/efi", "/home"}) {
		t.Errorf("with a failure: %+v", got)
	}
}

func TestChoose(t *testing.T) {
	mounts := parseMountinfo([]byte(`1 0 8:1 / / rw - ext4 /dev/sda1 rw
2 1 8:2 / /srv rw - ext4 /dev/sda2 rw
3 1 8:1 /data /srv rw - ext4 /dev/sda1 rw
4 1 8:2 /x /opt/x rw - ext4 /dev/sda2 rw
5 1 8:3 / /var rw - ext4 /dev/sda3 rw
6 1 8:3 / /var rw - ext4 /dev/sda3 rw
7 1 0:30 / /swapfile rw - swap /dev/sda4 rw
8 1 0:31 / /data/a\134b rw - zfs tank/data rw
9 1 0:32 / /var/lib/docker/zfs/graph/abc rw - zfs tank/docker/abc rw
10 1 0:33 / /mnt/fuse rw - fuse.sshfs host:/x rw
`))
	if len(mounts) != 10 || mounts[7].mountPoint != `/data/a\b` {
		t.Fatalf("%+v", mounts)
	}
	measure, hidden := choose(mounts)
	var points []string
	for _, m := range measure {
		points = append(points, m.mountPoint)
	}
	// sda2 at /srv lies under a later mount of sda1, so it is measured where else it is mounted. A later mount of the same
	// device at the same place covers nothing. Neither swap nor a source outside /dev with major 0 counts, except a ZFS
	// dataset that is not a layer of Docker.
	if !slices.Equal(points, []string{"/", "/opt/x", "/var", `/data/a\b`}) || len(hidden) != 0 {
		t.Errorf("measure %q, hidden %q", points, hidden)
	}
}

func TestStorageTakesAtMostWhatTheServiceTakes(t *testing.T) {
	dir := t.TempDir()
	var lines strings.Builder
	sizes := map[string][3]uint64{}
	for i := range MaxFileSystems + 6 {
		p := fmt.Sprintf("/srv/d%03d", i)
		fmt.Fprintf(&lines, "%d 1 8:%d / %s rw - ext4 /dev/sdx%d rw\n", i+2, i, p, i)
		sizes[p] = [3]uint64{10, 5, 5}
	}
	if err := os.MkdirAll(filepath.Join(dir, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "self", "mountinfo"), []byte(lines.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := (&Reader{Proc: dir, Statfs: statfs(sizes)}).Storage()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.FileSystems) != MaxFileSystems || got.FileSystems[0].MountPoint != "/srv/d000" {
		t.Errorf("%d file systems, the first %q", len(got.FileSystems), got.FileSystems[0].MountPoint)
	}
}
