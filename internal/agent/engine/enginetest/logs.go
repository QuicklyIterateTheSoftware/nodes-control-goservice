package enginetest

import (
	"encoding/binary"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// entry is one of the log's file: a line with its end, or a piece of one without.
type entry struct {
	at     time.Time
	stderr bool
	data   string
}

// piece is the length in which Docker takes a long line apart.
const piece = 16 << 10

// Log writes lines (without their ends) to the log of a container, now. The stream is stdout or stderr.
func (e *Engine) Log(name, stream string, lines ...string) {
	e.t.Helper()
	for _, l := range lines {
		e.Write(name, e.now(), stream, l+"\n")
	}
}

// Write writes a text to the log at a time, as it is: one that does not end with a line's end leaves the line open.
func (e *Engine) Write(name string, at time.Time, stream, text string) {
	e.t.Helper()
	if stream != "stdout" && stream != "stderr" {
		e.t.Errorf("the fake Docker: %q is not a stream", stream)
	}
	e.with(name, func(c *container) {
		for line := range strings.Lines(text) {
			for body := strings.TrimSuffix(line, "\n"); len(body) >= piece; body = body[piece:] {
				c.log = append(c.log, entry{at, stream == "stderr", body[:piece]})
				line = line[piece:]
			}
			if line != "" {
				c.log = append(c.log, entry{at, stream == "stderr", line})
			}
		}
	})
}

func (e *Engine) getLogs(c call, name string) error {
	out, err := c.flag("stdout"), c.flag("stderr")
	if !out && !err {
		return refuse(400, "Bad parameters: you must choose at least one stream")
	}
	if c.flag("follow") {
		return refuse(501, "the fake does not follow logs")
	}
	since, bad := parseUnix(c.query("since"))
	if bad != nil {
		return bad
	}
	until, bad := parseUnix(c.query("until"))
	if bad != nil {
		return bad
	}
	e.mu.Lock()
	one, bad := e.find(name)
	if bad == nil && one.removing {
		bad = refuse(409, "can not get logs from container which is dead or marked for removal")
	}
	if bad != nil {
		e.mu.Unlock()
		return bad
	}
	entries, tty := slices.Clone(one.log), one.tty
	e.mu.Unlock()

	// The last entries first, and of these the ones within the times.
	if n, notNumber := strconv.Atoi(c.query("tail")); notNumber == nil && n >= 0 && n < len(entries) {
		entries = entries[len(entries)-n:]
	}
	c.writeLog(entries, tty, out, err, since, until)
	return nil
}

func (c call) writeLog(entries []entry, tty, out, err bool, since, until time.Time) {
	kind := "application/vnd.docker.multiplexed-stream"
	if tty {
		kind = "application/vnd.docker.raw-stream"
	}
	c.w.Header().Set("Content-Type", kind)
	c.w.WriteHeader(200)
	_ = http.NewResponseController(c.w).Flush()
	for _, l := range entries {
		if !since.IsZero() && l.at.Before(since) {
			continue
		}
		// From the first one on, Docker does not look at it any more.
		since = time.Time{}
		if !until.IsZero() && l.at.After(until) {
			break
		}
		if !tty && (l.stderr && !err || !l.stderr && !out) {
			continue
		}
		data := l.data
		if tty && strings.HasSuffix(data, "\n") {
			data = strings.TrimSuffix(data, "\n") + "\r\n"
		}
		if c.flag("timestamps") {
			data = l.at.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") + " " + data
		}
		frame := []byte(data)
		if !tty {
			head := make([]byte, 8, 8+len(data))
			head[0] = 1
			if l.stderr {
				head[0] = 2
			}
			binary.BigEndian.PutUint32(head[4:], uint32(len(data)))
			frame = append(head, data...)
		}
		if _, gone := c.w.Write(frame); gone != nil {
			return
		}
	}
}
