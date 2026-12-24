package server

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// Many clients take a bounded memory, and none of them gets its limit back by it.
func TestTheClientsAreBounded(t *testing.T) {
	l := NewLimits()
	l.PerClient = func() *rate.Limiter { return rate.NewLimiter(rate.Every(time.Hour), 1) }
	download := func(client string) bool {
		done, ok := l.publicDownload(client)
		if ok {
			done()
		}
		return ok
	}
	if !download("greedy") || download("greedy") {
		t.Fatal("the limit of one client")
	}
	allowed := 0
	for i := range 2 * maxClients {
		if download(fmt.Sprint(i)) {
			allowed++
		}
	}
	if len(l.clients) > maxClients+1 || allowed > maxClients+1 || download("greedy") || len(l.running) != 0 {
		t.Errorf("%d clients in memory, %d downloads", len(l.clients), allowed)
	}
}

// Four downloads run at once, one for a client. Being refused for that costs a client nothing.
func TestDownloadsAtOnce(t *testing.T) {
	l := NewLimits()
	var done []func()
	for i := range 4 {
		d, ok := l.publicDownload(fmt.Sprint(i))
		if !ok {
			t.Fatalf("download %d", i)
		}
		done = append(done, d)
		if _, ok := l.publicDownload(fmt.Sprint(i)); ok {
			t.Errorf("a second one of client %d", i)
		}
	}
	for range 10 {
		if _, ok := l.publicDownload("late"); ok {
			t.Error("a fifth at once")
		}
	}
	done[0]()
	for n := range 5 {
		d, ok := l.publicDownload("late")
		if !ok {
			t.Fatalf("its download %d", n)
		}
		d()
	}
	if _, ok := l.publicDownload("late"); ok {
		t.Error("more than its rate")
	}
}

type slowWriter struct {
	http.ResponseWriter
	pause time.Duration
	n     int
}

func (w *slowWriter) Write(b []byte) (int, error) {
	time.Sleep(w.pause)
	w.n += len(b)
	return len(b), nil
}

// A download that crawls is ended, outside only.
func TestASlowDownloadIsEnded(t *testing.T) {
	start, least := slowStart, slowest
	defer func() { slowStart, slowest = start, least }()
	slowStart, slowest = 50*time.Millisecond, 10<<20
	content := make([]byte, 4<<20)
	slow := &slowWriter{pause: 20 * time.Millisecond}
	if err := (Deps{public: "x"}).send(slow, content); !errors.Is(err, errSlow) || slow.n > 1<<20 {
		t.Errorf("%v after %d bytes", err, slow.n)
	}
	for d, w := range map[*Deps]*slowWriter{{public: "x"}: {}, {}: {pause: 100 * time.Millisecond}} {
		if err := d.send(w, content); err != nil || w.n != len(content) {
			t.Errorf("%v after %d bytes", err, w.n)
		}
	}
}
