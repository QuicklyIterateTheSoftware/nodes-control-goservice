package services

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const noAnswer = "the swarm does not answer the agent now"

// questions are those that need to know the swarm. Each gives the problem of its answer.
var questions = map[string]func(ctx context.Context, l *Loop) string{
	"comparison": func(ctx context.Context, l *Loop) string {
		return text(l.Compare(ctx, control.ServiceQuestion{ID: "q", Service: of(one, 1, "app:1")}).Problem)
	},
	"logs": func(ctx context.Context, l *Loop) string {
		return text(l.ServiceLogs(ctx, control.ServiceLogQuestion{ID: "q", Service: one, Limit: 10}).Problem)
	},
}

// A question that comes before the first look is over waits for it: the swarm was not asked yet, so nobody can say that it does not answer.
func TestAQuestionBeforeTheFirstLook(t *testing.T) {
	known := map[string]string{"comparison": "", "logs": "the service is not in Docker"}
	for name, ask := range questions {
		t.Run(name, func(t *testing.T) {
			w := silence(t)
			looks, goOn := make(chan struct{}), make(chan struct{})
			w.d.Meanwhile("GET", "/info", func() { close(looks); <-goOn })
			w.start()
			<-looks

			// Nobody waits for longer than the question does.
			short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			ask(short, w.l)
			if short.Err() == nil {
				t.Error("answered before the first look was over")
			}

			answer := make(chan string, 1)
			go func() { answer <- ask(t.Context(), w.l) }()
			select {
			case problem := <-answer:
				t.Errorf("answered before the first look was over: %q", problem)
				close(goOn)
				return
			case <-time.After(100 * time.Millisecond):
			}
			close(goOn)
			if problem := <-answer; problem != known[name] {
				t.Errorf("after the first look: %q, want %q", problem, known[name])
			}
		})
	}
}

// A first look that finds no swarm is over too: a question hears so at once, and does not wait for a better look.
func TestAQuestionAfterAFirstLookWithoutASwarm(t *testing.T) {
	for state, set := range map[string]func(w *world){
		"the swarm is away":    func(w *world) { w.d.SetSwarmAway(true) },
		"Docker is away":       func(w *world) { w.d.Shutdown() },
		"not in a swarm":       func(w *world) { w.d.SetSwarm("none") },
		"the look has a fault": func(w *world) { w.hook = func() { panic("a fault") } },
	} {
		for name, ask := range questions {
			t.Run(state+"/"+name, func(t *testing.T) {
				w := silence(t)
				set(w)
				w.start()
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second) // as long as the session gives it
				defer cancel()
				if problem := ask(ctx, w.l); problem != noAnswer {
					t.Errorf("%q, want %q", problem, noAnswer)
				}
				if ctx.Err() != nil {
					t.Error("the question waited to its end")
				}
			})
		}
	}
}
