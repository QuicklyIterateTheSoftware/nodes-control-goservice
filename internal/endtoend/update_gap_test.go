package endtoend

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The files in testdata/gap are the notes of gapSystemctl and the lines of the journal that count, from three runs of uninstall-loop on 2026-12-29.
func gapFile(t *testing.T, name string) (notes, journal string) {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", "gap", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	notes, journal, found := strings.Cut(string(text), "\n\n")
	if !found {
		t.Fatalf("%s has no journal", name)
	}
	return notes, journal
}

func TestJudgeGapProvesTheRunsOfTheLogs(t *testing.T) {
	files, _ := filepath.Glob("testdata/gap/*.txt")
	if len(files) != 8 {
		t.Fatalf("%d files, not 8", len(files))
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".txt")
		gap, _, _ := strings.Cut(name, "-")
		notes, journal := gapFile(t, name)
		if v := judgeGap(gap, notes, journal); v.proof == "" || v.late != 0 {
			t.Errorf("%s: no proof: %s; late helpers: %d", name, v.why, v.late)
		}
	}
}

func TestJudgeGapCounterExamples(t *testing.T) {
	const (
		lock, network = "lock-run1-round10", "network-run3-round12"
		started       = "[ 1084.150000] vm systemd[1]: Started nodes-agent-update-install.service"
		starting      = "[ 1318.040000] vm systemd[1]: Starting nodes-agent.service"
	)
	for _, c := range []struct {
		what, file string
		change     []string // pairs of old and new, in the notes and the journal
		why        string
		late       int
	}{
		{"the helper began before the old one ended", lock, []string{started, "[ 1083.700000] vm systemd[1]: Started nodes-agent-update-install.service", "[ 1083.750000]", "[ 1084.200000]", "[ 1083.780000]", "[ 1084.210000]"}, "no new helper", 0},
		{"no old helper ended, and one runs since before the gap", lock, []string{"[ 1083.750000] vm systemd[1]: nodes-agent-update-install.service: Deactivated", "[ 1083.750000] vm systemd[1]: nodes-agent-update-install.service: Consumed"}, "no new helper", 0},
		{"the helper began after the gap", lock, []string{started, "[ 1090.000000] vm systemd[1]: Started nodes-agent-update-install.service"}, "no new helper", 0},
		{"the new helper ended in the gap", lock, []string{"[ 1102.940000] vm systemd[1]: nodes-agent.service: Deactivated", "[ 1086.000000] vm systemd[1]: nodes-agent-update-install.service: Deactivated"}, "no new helper", 0},
		{"nobody has the lock", lock, []string{"after 8144", "after"}, "did not have the lock", 0},
		{"the uninstall has the lock", lock, []string{"after 8144", "after 8126"}, "did not have the lock", 0},
		{"no helper runs and nobody has the lock", lock, []string{"after 8144", "after", "helper 8144", "helper"}, "did not have the lock", 0},
		{"the time was over", lock, []string{"helper 8144", "tried no\nhelper 8144"}, "time was over", 0},
		{"a mark is missing", lock, []string{"trial-gap[8222]: closed", "trial-gap[8222]: "}, "marks", 0},
		{"the gap did not close", lock, []string{"closed 1089.76", ""}, "did not open and close", 0},

		{"the network began and started before the gap", network, []string{starting, "[ 1315.200000] vm systemd[1]: Starting nodes-agent.service", "pid=9788", "pid=9730"}, "did not begin in the gap", 0},
		{"the network began before the gap, its start line ran in it", network, []string{starting, "[ 1315.680000] vm systemd[1]: Starting nodes-agent.service"}, "did not begin in the gap", 0},
		{"the network began after the gap", network, []string{starting, "[ 1320.300000] vm systemd[1]: Starting nodes-agent.service", "pid=9788", "pid=9830"}, "did not begin in the gap", 0},
		{"the network began in the gap, the start line is one of before", network, []string{"pid=9788", "pid=9730"}, "start line", 0},
		{"the start line began after the gap", network, []string{"pid=9788", "pid=9830"}, "start line", 0},
		{"the start line still ran when the gap closed", network, []string{"stop_time=[Tue 2026-12-29 12:40:30 UTC] ; pid=9788 ; code=exited", "stop_time=[n/a] ; pid=9788 ; code=(null)"}, "start line", 0},
		{"the uninstall lost the lock", network, []string{"after 9725", "after"}, "all the time", 0},
		{"a helper began although the uninstall had the lock", network, []string{"[ 1322.920000] vm systemd[1]: Stopped nodes-agent.service", "[ 1322.920000] vm systemd[1]: Started nodes-agent-update-install.service"}, "", 1},
	} {
		t.Run(c.what, func(t *testing.T) {
			notes, journal := gapFile(t, c.file)
			text := notes + "\n\n" + journal
			for i := 0; i < len(c.change); i += 2 {
				if strings.Count(text, c.change[i]) != 1 {
					t.Fatalf("%q is there %d times, not once", c.change[i], strings.Count(text, c.change[i]))
				}
				text = strings.Replace(text, c.change[i], c.change[i+1], 1)
			}
			notes, journal, _ = strings.Cut(text, "\n\n")
			lines := strings.Split(strings.TrimSpace(journal), "\n")
			slices.SortStableFunc(lines, func(a, b string) int { return strings.Compare(a[:14], b[:14]) }) // a changed time is a changed place
			journal = strings.Join(lines, "\n")
			gap, _, _ := strings.Cut(c.file, "-")
			v := judgeGap(gap, notes, journal)
			if (v.proof != "") != (c.why == "") || !strings.Contains(v.why, c.why) || v.late != c.late {
				t.Errorf("proof %q, why %q, late %d; want why %q, late %d", v.proof, v.why, v.late, c.why, c.late)
			}
		})
	}
}
