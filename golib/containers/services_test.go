package containers

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// deployment is what nodes-control really sent of one (internal/server/live_test.go writes it there), and where its first state ends.
func deployment(t *testing.T) (all []string, ready int) {
	t.Helper()
	all = recording(t, "testdata/services.txt")
	if ready = slices.Index(all, `{"kind":"ready"}`); ready < 0 || !strings.Contains(all[len(all)-1], `"gone":true`) {
		t.Fatalf("%q", all)
	}
	return all, ready
}

func following(t *testing.T, o FollowOptions, end func(cancel func()) FollowOptions) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	more := end(cancel)
	more.Service, more.HTTP = o.Service, o.HTTP
	if err := Follow(ctx, more); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatal("it does not end")
	}
}

func TestADeployment(t *testing.T) {
	all, _ := deployment(t)
	s := service(t, all)
	var said []string
	var healthy, failed, done bool
	following(t, FollowOptions{Service: s.URL, HTTP: s.Client()}, func(cancel func()) FollowOptions {
		return FollowOptions{
			SwarmService: func(v SwarmService) {
				said = append(said, v.State+" "+v.Result.Outcome)
				healthy = healthy || v.Result.HealthySince != nil && v.Result.Outcome == OutcomePending
				done = done || v.Done("d1")
				if v.Done("d1") && v.Generation != 1 || v.Done("d3") {
					t.Errorf("%+v", v)
				}
				if v.Done("d2") && v.Result.Outcome == OutcomeRolledBack {
					f := v.Result.FailedTasks
					failed = len(f) == 1 && *f[0].ExitCode == 1 && *f[0].Node.Target == "alpha" && *v.Result.Reason == "unhealthy"
				}
			},
			SwarmServiceGone: func(id string) { said = append(said, "gone "+id[len(id)-1:]); cancel() },
			Gone:             func(id string) { t.Errorf("a container is gone: %s", id) },
		}
	})
	if !healthy || !failed || !done || said[0] != "waiting pending" || said[len(said)-1] != "gone 1" {
		t.Errorf("%v %v %v %q", healthy, failed, done, said)
	}
}

// After a connection to a nodes-control from before nodes-73, which names no service, none of those that are there is gone.
func TestAMissedEndOfAService(t *testing.T) {
	first, _ := deployment(t)
	row, _ := json.Marshal(SwarmService{ID: lost})
	s := service(t, append(first[:len(first)-1:len(first)-1], `{"kind":"service","id":"`+lost+`","row":`+string(row)+`}`), []string{`{"kind":"ready"}`})
	var gone []string
	following(t, FollowOptions{Service: s.URL, HTTP: s.Client()}, func(cancel func()) FollowOptions {
		return FollowOptions{
			SwarmService: func(SwarmService) {},
			SwarmServiceGone: func(id string) {
				gone = append(gone, id)
				if id == lost {
					time.AfterFunc(500*time.Millisecond, cancel)
				}
			},
			HeldSwarmServices: func() []string { return []string{fresh} },
		}
	})
	if !slices.Equal(gone, []string{lost}) {
		t.Errorf("gone are %q", gone)
	}
}
