package engine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// EventFilter chooses events. Values of one field are alternatives, except the labels; the fields all have to fit.
type EventFilter struct {
	// Types are container, volume, network, image, daemon and others.
	Types []string
	// Actions are create, start, die, stop, kill, oom, destroy, update, pause, unpause, health_status, reload and others. Without a choice each health check
	// brings three more events (exec_create, exec_start, exec_die).
	Actions []string
	// Labels are "name" or "name=value". Only events of containers carry labels: with one here none of volumes, networks or the daemon comes.
	Labels []string
	// Since brings the events since then first, as far as Docker still has them (the last 256 of all).
	Since time.Time
}

// Event is something that happened.
type Event struct {
	Type string
	// Action is without what the API puts behind it: "health_status: healthy" is health_status with the Detail healthy.
	Action, Detail string
	// ID is the container's or network's, or the volume's name.
	ID string
	// Attributes are, of a container, its labels, name, image, and exitCode when it died.
	Attributes map[string]string
	At         time.Time
}

// EventStream brings events until it is closed, its context ends or the connection breaks.
type EventStream struct {
	c      *Client
	ctx    context.Context
	cancel context.CancelCauseFunc
	body   io.Closer
	in     *messages
}

const opEvents = "follow events"

// Events begins to follow. Docker says that it listens a moment before it does: whoever lists the containers next should ask for events
// Since a little earlier.
func (c *Client) Events(ctx context.Context, filter EventFilter) (*EventStream, error) {
	query := url.Values{}
	of := map[string][]string{"type": filter.Types, "event": filter.Actions, "label": filter.Labels}
	if f := filters(of); f != "{}" {
		query.Set("filters", f)
	}
	if !filter.Since.IsZero() {
		query.Set("since", unixNano(filter.Since))
	}
	ctx, cancel := context.WithCancelCause(ctx)
	// Only the beginning has a timeout.
	timer := time.AfterFunc(c.within(callTimeout), func() { cancel(errTimeout) })
	res, err := c.send(ctx, request{op: opEvents, method: http.MethodGet, path: "/events", query: query})
	timer.Stop()
	if err != nil {
		cancel(nil)
		return nil, err
	}
	return &EventStream{c: c, ctx: ctx, cancel: cancel, body: res.Body, in: newMessages(res.Body)}, nil
}

// Next waits for an event. After an error there are no more; the end of the connection is an error for which IsUnreachable holds.
func (s *EventStream) Next() (Event, error) {
	var e struct {
		Type, Action string
		Actor        struct {
			ID         string
			Attributes map[string]string
		}
		Time     int64 `json:"time"`
		TimeNano int64 `json:"timeNano"`
	}
	if err := s.in.next(&e); err != nil {
		err = s.c.unread(s.ctx, opEvents, err)
		s.Close()
		return Event{}, err
	}
	out := Event{Type: e.Type, ID: e.Actor.ID, Attributes: e.Actor.Attributes, At: time.Unix(e.Time, 0).UTC()}
	if e.TimeNano != 0 {
		out.At = time.Unix(0, e.TimeNano).UTC()
	}
	out.Action, out.Detail, _ = strings.Cut(e.Action, ": ")
	if strings.HasPrefix(out.Action, "exec_") {
		// It is a whole command line, and may have a secret in it.
		out.Detail = ""
	}
	return out, nil
}

// Close ends it; a Next that waits returns.
func (s *EventStream) Close() {
	s.cancel(errClosed)
	_ = s.body.Close()
}

var errClosed = errors.New("closed")
