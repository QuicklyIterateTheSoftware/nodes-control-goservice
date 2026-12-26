package runner

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// pages reads a log to its end.
func (w *world) pages(id string, limit int, cursor *string) (lines []string, next *string) {
	w.t.Helper()
	for range 10000 {
		a := w.r.Logs(w.t.Context(), control.LogQuestion{ID: "q", Container: id, Cursor: cursor, Limit: limit})
		raw, _ := json.Marshal(a)
		if a.Problem != nil || len(a.Lines) > limit || len(raw) > control.MaxLogAnswer {
			w.t.Fatalf("%d lines, %d bytes, %v", len(a.Lines), len(raw), a.Problem)
		}
		if len(a.Lines) == 0 {
			return lines, cursor
		}
		for _, l := range a.Lines {
			lines = append(lines, l.Stream+" "+l.Text)
		}
		cursor = a.NextCursor
	}
	w.t.Fatal("it does not end")
	return nil, nil
}

func TestLogs(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	if lines, next := w.pages(one, 10, nil); lines != nil || next != nil {
		t.Errorf("%q %v", lines, next)
	}
	// Many lines with the same time, and times that cross: Docker writes two streams.
	at := time.Now()
	random := rand.New(rand.NewPCG(1, 2))
	var all []string
	write := func(n int) {
		for range n {
			stream := []string{"stdout", "stderr"}[random.IntN(2)]
			text := fmt.Sprint("line ", len(all))
			w.d.Write(named(one), at.Add(time.Duration(random.IntN(4)-2)), stream, text+"\n")
			all = append(all, stream+" "+text)
			if random.IntN(8) == 0 {
				at = at.Add(3)
			}
		}
	}
	write(300)
	for _, limit := range []int{1, 2, 7, 100, 1000} {
		if got, _ := w.pages(one, limit, nil); !slices.Equal(got, all) {
			t.Errorf("%d lines in pages of %d", len(got), limit)
		}
	}
	got, next := w.pages(one, 50, nil)
	for range 20 { // it follows
		write(random.IntN(5))
		var more []string
		more, next = w.pages(one, 3, next)
		got = append(got, more...)
	}
	if !slices.Equal(got, all) {
		t.Errorf("%d of %d lines", len(got), len(all))
	}
	// The clock was set back by an hour: more lines than one reading has come after the latest time.
	at = at.Add(-time.Hour)
	write(1500)
	more, next := w.pages(one, 1000, next)
	if got = append(got, more...); !slices.Equal(got, all) {
		t.Errorf("%d of %d lines after the clock was set back", len(got), len(all))
	}

	// It works when the container is stopped, too.
	w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedStopped })
	w.reaches(one, control.StateStopped, 1)
	if got, _ := w.pages(one, 1000, nil); len(got) != len(all) {
		t.Errorf("%d lines of a stopped one", len(got))
	}

	for name, q := range map[string]control.LogQuestion{"none": {Container: two, Limit: 1}, "bad": {Container: one, Limit: 1, Cursor: &[]string{"x-1"}[0]}} {
		if a := w.r.Logs(t.Context(), q); a.Problem == nil || a.Lines == nil || len(a.Lines) != 0 {
			t.Errorf("%s: %+v", name, a)
		}
	}
	// A log of the next generation begins after the cursor of the old one.
	w.change(one, func(c *control.WantedContainer) { c.Wanted, c.Generation = control.WantedRunning, 2 })
	w.reaches(one, control.StateRunning, 2)
	w.d.Write(named(one), time.Now().Add(time.Hour), "stdout", "new 1\nnew 2\n")
	if got, _ := w.pages(one, 1, next); !slices.Equal(got, []string{"stdout new 1", "stdout new 2"}) {
		t.Errorf("%q", got)
	}
	w.d.Shutdown()
	if a := w.r.Logs(t.Context(), control.LogQuestion{Container: one, Limit: 1}); a.Problem == nil || *a.Problem != "Docker does not answer" {
		t.Errorf("%+v", a)
	}
}

// Long lines are cut, and a page is never larger than an answer may be.
func TestLargeLogs(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	at := time.Now()
	for i := range 100 {
		w.d.Write(named(one), at, "stdout", fmt.Sprintf("%03d", i)+strings.Repeat("\x01", 20<<10)+"\n") // six bytes each in JSON
	}
	got, _ := w.pages(one, 1000, nil)
	if len(got) != 100 {
		t.Fatalf("%d lines", len(got))
	}
	for i, l := range got {
		if !strings.HasPrefix(l, fmt.Sprintf("stdout %03d", i)) || len(l) != len("stdout ")+16<<10 {
			t.Errorf("line %d has %d bytes", i, len(l))
		}
	}
}
