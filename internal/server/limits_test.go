package server

import (
	"fmt"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// Many clients take a bounded memory, and none of them gets its limit back by it.
func TestTheClientsAreBounded(t *testing.T) {
	l := NewLimits()
	l.PublicDownloads = rate.NewLimiter(rate.Inf, 0)
	l.PerClient = func() *rate.Limiter { return rate.NewLimiter(rate.Every(time.Hour), 1) }
	if !l.publicDownload("greedy") || l.publicDownload("greedy") {
		t.Fatal("the limit of one client")
	}
	allowed := 0
	for i := range 2 * maxClients {
		if l.publicDownload(fmt.Sprint(i)) {
			allowed++
		}
	}
	if len(l.clients) > maxClients+1 || allowed > maxClients+1 || l.publicDownload("greedy") {
		t.Errorf("%d clients in memory, %d downloads", len(l.clients), allowed)
	}
}
