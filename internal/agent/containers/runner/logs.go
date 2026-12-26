package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	// logRoom is for the lines of one answer in bytes of JSON. The rest of it needs little.
	logRoom = control.MaxLogAnswer - 4<<10
	// logBytes is how much text is read for them.
	logBytes = 1 << 20
)

// cursor is where the next page begins. Docker finds only times, and many lines can have the same one: so it is a time, and
// how many lines from the first one of that time on were given already. The time is the latest so far, and not always that of
// the last line: Docker writes two streams, and their times can cross.
type cursor struct {
	at   time.Time
	past int
}

func (c cursor) String() string {
	return strconv.FormatInt(c.at.UnixNano(), 10) + "-" + strconv.Itoa(c.past)
}

func parseCursor(text string) (cursor, error) {
	at, past, ok := strings.Cut(text, "-")
	nano, err := strconv.ParseInt(at, 10, 64)
	n, err2 := strconv.Atoi(past)
	if !ok || err != nil || err2 != nil || nano <= 0 || n < 1 {
		return cursor{}, errors.New("the cursor is none that an answer had")
	}
	return cursor{time.Unix(0, nano).UTC(), n}, nil
}

// Logs is of containers.Loop.
func (r *Runner) Logs(ctx context.Context, q control.LogQuestion) (a control.LogAnswer) {
	none := func(problem string) control.LogAnswer {
		return control.LogAnswer{Lines: []control.LogLine{}, NextCursor: q.Cursor, Problem: &problem}
	}
	if r.guard("the logs of a container", func() { a = r.logs(ctx, q, none) }) {
		return none("the agent of the node has a fault; its log says more")
	}
	return a
}

func (r *Runner) logs(ctx context.Context, q control.LogQuestion, none func(string) control.LogAnswer) control.LogAnswer {
	from := cursor{}
	if q.Cursor != nil {
		var err error
		if from, err = parseCursor(*q.Cursor); err != nil {
			return none(err.Error())
		}
	}
	there, err := r.find(ctx, q.Container)
	if err != nil {
		return none(words(err))
	}
	if len(there) == 0 {
		return none("there is no container on the node, and so no logs: it was not made yet, or it is gone")
	}
	limit := min(max(q.Limit, 1), 1000)
	got, err := r.docker.Logs(ctx, there[0].ID, engine.LogOptions{Since: from.at, Skip: from.past, Timestamps: true, Limit: limit, MaxBytes: logBytes})
	if err != nil && len(got.Lines) == 0 {
		var e *engine.Error
		if errors.As(err, &e) && e.Status == 501 {
			return none("the logs of this container cannot be read: Docker is set up to send them elsewhere")
		}
		return none("the logs cannot be read: " + words(err))
	}
	if len(got.Lines) == 0 && got.Problem != "" {
		return none(clip("Docker cannot read the log: " + got.Problem))
	}
	if err != nil {
		// The last line may be half of one. The next page begins with it.
		if got.Lines = got.Lines[:len(got.Lines)-1]; len(got.Lines) == 0 {
			return none("the logs cannot be read: " + words(err))
		}
	}
	out := control.LogAnswer{Lines: []control.LogLine{}, NextCursor: q.Cursor}
	room := logRoom
	for _, l := range got.Lines {
		one := control.LogLine{At: l.At, Stream: l.Stream, Text: l.Text}
		raw, _ := json.Marshal(one)
		if room -= len(raw) + 1; room < 0 && len(out.Lines) > 0 {
			break
		}
		out.Lines = append(out.Lines, one)
		if l.At.After(from.at) {
			from = cursor{at: l.At}
		}
		from.past++
	}
	if len(out.Lines) > 0 {
		next := from.String()
		out.NextCursor = &next
	}
	return out
}
