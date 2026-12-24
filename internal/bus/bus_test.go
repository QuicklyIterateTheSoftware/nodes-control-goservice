package bus

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
)

type fake struct {
	deleted []string
	pokes   int
	err     error
}

func (f *fake) TargetDeleted(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return f.err
}
func (f *fake) Poke() { f.pokes++ }

func TestListeners(t *testing.T) {
	nodes := &fake{}
	listeners := Listeners(nodes, "dev", slog.New(slog.DiscardHandler))
	deleted, renamed := listeners[0], listeners[1]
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
}
