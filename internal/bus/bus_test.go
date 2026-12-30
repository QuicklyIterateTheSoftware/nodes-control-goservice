package bus

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-eventstream-golib"
)

type fake struct {
	deleted []string
	users   []string
	pokes   int
	err     error
}

func (f *fake) TargetDeleted(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return f.err
}
func (f *fake) Poke() { f.pokes++ }
func (f *fake) UserDeleted(_ context.Context, id string) error {
	f.users = append(f.users, id)
	return f.err
}

func TestListeners(t *testing.T) {
	nodes := &fake{}
	listeners := Listeners(nodes, "dev", slog.New(slog.DiscardHandler))
	deleted, renamed, user := listeners[0], listeners[1], listeners[2]
	for _, l := range listeners {
		if !l.Selects(eventstream.Frame{Environment: "dev"}) || l.Selects(eventstream.Frame{Environment: "prod"}) {
			t.Errorf("%s: another environment", l.ConsumerID)
		}
	}
	handle := func(l eventstream.Listener, payload string) error {
		return l.Handle(t.Context(), nil, eventstream.Frame{ID: "e", Payload: payload})
	}
	for _, wrong := range []string{"{", "{}", `{"targetId":"nowhere"}`} {
		if err := handle(deleted, wrong); err != nil || len(nodes.deleted) != 0 {
			t.Errorf("%s: %v, %v", wrong, err, nodes.deleted)
		}
	}
	const id = "0198c0de-0000-7000-8000-000000000001"
	if err := handle(deleted, `{"targetId":"`+id+`","targetName":"laptop"}`); err != nil || len(nodes.deleted) != 1 || nodes.deleted[0] != id {
		t.Errorf("%v, %v", err, nodes.deleted)
	}
	nodes.err = errors.New("no database")
	if err := handle(deleted, `{"targetId":"`+id+`"}`); err == nil {
		t.Error("a deletion that failed is settled")
	}
	if err := handle(renamed, `{"targetId":"`+id+`"}`); err != nil || nodes.pokes != 1 {
		t.Errorf("%v, %d pokes", err, nodes.pokes)
	}
	for _, wrong := range []string{"{", "{}", `{"userId":"somebody"}`} {
		if err := handle(user, wrong); err != nil || len(nodes.users) != 0 {
			t.Errorf("%s: %v, %v", wrong, err, nodes.users)
		}
	}
	if err := handle(user, `{"userId":"`+id+`"}`); err == nil || len(nodes.users) != 1 || nodes.users[0] != id {
		t.Errorf("%v, %v: a person whose devices stay is not settled", err, nodes.users)
	}
	if !user.ReplayFromEpoch {
		t.Error("a person who is deleted before the first start keeps their devices")
	}
}

type recorder struct{ sent []eventstream.Event }

func (r *recorder) Publish(_ context.Context, e eventstream.Event) (string, error) {
	r.sent = append(r.sent, e)
	return "", nil
}

func TestPublishedEventsAreKept(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var names []string
	for what, send := range map[string]func(Publisher){
		"Announce": func(to Publisher) { Announce(to, log)(t.Context(), apigen.Suggestion{}) },
		"Removed": func(to Publisher) {
			reason := apigen.DeviceRemovalReasonRemoved
			_ = Removed(to)(t.Context(), apigen.Device{RemovedAt: new(time.Time), RemovedReason: &reason})
		},
		"Changed": func(to Publisher) { Changed(to, log)(t.Context(), []nodes.Changes{}) },
	} {
		to := &recorder{}
		send(to)
		if len(to.sent) != 1 || to.sent[0].Keep != eventstream.KeepDays(30) {
			t.Fatalf("%s: %+v", what, to.sent)
		}
		names = append(names, to.sent[0].Name)
	}
	for _, name := range []string{nodes.NodeLost, nodes.NodeBack, nodes.NodeMaintenanceStarted, nodes.NodeMaintenanceEnded, nodes.NodeOomKilled} {
		to, happened := &recorder{}, nodes.Happening{ID: "0198c0de-0000-7000-8000-000000000001", Name: name}
		if err := Happened(to)(t.Context(), happened); err != nil || len(to.sent) != 1 || to.sent[0].Keep != eventstream.KeepDays(30) || to.sent[0].ID != happened.ID {
			t.Fatalf("%s: %v, %+v", name, err, to.sent)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	if want := slices.Sorted(maps.Keys(keep)); !slices.Equal(names, want) {
		t.Errorf("published %v, the table has %v", names, want)
	}
}

func TestPublishUnknownName(t *testing.T) {
	to := &recorder{}
	err := publish(t.Context(), to, eventstream.Event{Name: "NodeUnheardOf"})
	if err == nil || !strings.Contains(err.Error(), "NodeUnheardOf") || len(to.sent) != 0 {
		t.Errorf("%v, %v", err, to.sent)
	}
}
