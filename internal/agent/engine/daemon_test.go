package engine

import (
	"os"
	"testing"
	"time"
)

func TestDaemonStart(t *testing.T) {
	dir := t.TempDir()
	pid, stat := dir+"/docker.pid", dir+"/stat"
	if at := daemonStart(pid, stat)(); !at.IsZero() {
		t.Error(at)
	}
	_ = os.WriteFile(stat, []byte("cpu 1 2\nbtime 1700000000\nprocesses 1\n"), 0o600)
	start := daemonStart(pid, stat)
	if at := start(); at.Unix() != 1700000000 {
		t.Error(at)
	}
	_ = os.WriteFile(pid, []byte("1"), 0o600)
	then := time.Now().Add(-time.Hour).Truncate(time.Second)
	_ = os.Chtimes(pid, then, then)
	if at := start(); !at.Equal(then) {
		t.Error(at)
	}
}
