package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxLine is where a line of a log is cut.
	MaxLine = 16 << 10

	defaultLogLines = 1000
	maxLogLines     = 10000
	defaultLogBytes = 4 << 20
	maxProblem      = 1 << 10
)

// LogOptions choose a part of a container's log.
type LogOptions struct {
	// Since and Until are included themselves. Zero is no bound.
	Since, Until time.Time
	// Tail is for the last lines only; 0 is all. Docker takes the last lines first, and then those of them that are within Since and Until.
	Tail int
	// Timestamps asks for LogLine.At.
	Timestamps bool
	// Skip leaves out so many lines, the first of which is at Since exactly: how one goes on after a page although other lines have the time of its
	// last one. When the first line is a later one, because the log was cut since, none is left out. It needs Since and Timestamps.
	Skip int
	// Limit is how many lines are read, from the oldest on: 0 is 1000, and more than 10000 is not possible.
	Limit int
	// MaxBytes ends the reading before the next line once the text has as many; 0 is 4 MiB. It bounds the memory to that and two lines.
	MaxBytes int
}

// LogLine is one line.
type LogLine struct {
	// At is Docker's time, exact to the nanosecond; zero without Timestamps.
	At time.Time
	// Stream is stdout or stderr. A container with a TTY has only stdout.
	Stream string
	// Text is without the line's end, valid UTF-8 and at most MaxLine long.
	Text string
	// Cut says that something of it is missing.
	Cut bool
}

// Logs is a part of a log, oldest first.
type Logs struct {
	Lines []LogLine
	// More says that there are lines after these, which Limit or MaxBytes left out.
	More bool
	// Problem is what Docker wrote into the log about its own trouble to read it, else "".
	Problem string
}

// Logs reads a part of a container's log. What came before an error is given beside it. A container whose log driver cannot be read has
// an error with status 501.
func (c *Client) Logs(ctx context.Context, id string, o LogOptions) (Logs, error) {
	const op = "read the log of container"
	if err := checkName(op, id); err != nil {
		return Logs{}, err
	}
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}}
	if o.Timestamps {
		query.Set("timestamps", "1")
	}
	if !o.Since.IsZero() {
		query.Set("since", unixNano(o.Since))
	}
	if !o.Until.IsZero() {
		query.Set("until", unixNano(o.Until))
	}
	if o.Tail > 0 {
		query.Set("tail", strconv.Itoa(o.Tail))
	}
	return c.logs(ctx, op, "/containers/"+id+"/logs", query, o)
}

func (c *Client) logs(ctx context.Context, op, path string, query url.Values, o LogOptions) (Logs, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, c.within(callTimeout), errTimeout)
	defer cancel()
	res, err := c.send(ctx, request{op: op, method: http.MethodGet, path: path, query: query})
	if err != nil {
		return Logs{}, err
	}
	defer res.Body.Close()

	in := newLogReader(res.Body, o)
	switch kind, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";"); kind {
	case "application/vnd.docker.multiplexed-stream":
		err = in.frames()
	case "application/vnd.docker.raw-stream":
		err = in.lines(stdout, -1)
	default:
		return Logs{}, &Error{Op: op, Message: "the answer is not a log"}
	}
	in.unfinished = err != nil
	switch {
	case errors.Is(err, errNoFrames):
		err = &Error{Op: op, Message: err.Error()}
	case errors.Is(err, errEnough) || err == nil:
		err = nil
	default:
		err = c.failure(ctx, op, err)
	}
	return in.end(), err
}

var (
	errEnough   = errors.New("enough")
	errNoFrames = errors.New("the log has something that is not a frame")
)

// The kinds of a frame. Docker writes its own errors as systemError.
const (
	stdout = iota
	stderr
	systemError
)

// pending is a line whose end did not come yet.
type pending struct {
	at    int // its place in the lines; -1 when there is none, and skipped for one that is left out
	stamp time.Time
	text  []byte
	cut   bool
}

const skipped = -2

type logReader struct {
	in         *bufio.Reader
	stamps     bool
	limit      int
	room       int
	skip       int
	since      time.Time
	begun      bool
	out        Logs
	open       [2]pending
	problem    []byte
	unfinished bool
}

func newLogReader(r io.Reader, o LogOptions) *logReader {
	l := &logReader{in: bufio.NewReaderSize(r, 32<<10), stamps: o.Timestamps, limit: o.Limit, room: o.MaxBytes, skip: o.Skip, since: o.Since}
	if l.limit <= 0 {
		l.limit = defaultLogLines
	}
	l.limit = min(l.limit, maxLogLines)
	if l.room <= 0 {
		l.room = defaultLogBytes
	}
	l.open[stdout].at, l.open[stderr].at = -1, -1
	return l
}

// frames reads what a container without a TTY has: eight bytes (the stream, three zeros, the length) before each piece. Docker writes one entry of
// its log as one frame.
func (l *logReader) frames() error {
	for {
		var head [8]byte
		if _, err := io.ReadFull(l.in, head[:]); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(head[4:]))
		if head[1] != 0 || head[2] != 0 || head[3] != 0 {
			return errNoFrames
		}
		var err error
		switch head[0] {
		case 0, 1: // 0 is stdin, which moby's own reader takes for stdout
			err = l.lines(stdout, size)
		case 2:
			err = l.lines(stderr, size)
		case 3:
			err = l.system(size)
		default:
			err = errNoFrames
		}
		if err != nil {
			return err
		}
	}
}

// system keeps the beginning of an error of Docker's own.
func (l *logReader) system(size int64) error {
	keep := min(size, int64(maxProblem-len(l.problem)))
	part, err := io.ReadAll(io.LimitReader(l.in, keep))
	l.problem = append(l.problem, part...)
	if err != nil {
		return err
	}
	if int64(len(part)) < keep {
		return io.ErrUnexpectedEOF
	}
	n, err := io.CopyN(io.Discard, l.in, size-keep)
	if err == io.EOF && n < size-keep {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// lines reads size bytes of a stream, or to the end when size is negative.
func (l *logReader) lines(stream int, size int64) error {
	whole := size < 0
	left := func(n int) int {
		if whole || int64(n) < size {
			return n
		}
		return int(size)
	}
	start := true
	for whole || size > 0 {
		if _, err := l.in.Peek(1); err != nil {
			return ended(err, whole)
		}
		if start {
			var at time.Time
			stamped := false
			if l.stamps {
				// There may be fewer bytes than this before the end: no error yet.
				b, _ := l.in.Peek(left(maxStamp))
				var n int
				if at, n, stamped = cutStamp(b); stamped {
					_, _ = l.in.Discard(n)
					size -= int64(n)
				}
			}
			if err := l.begin(stream, at, stamped); err != nil {
				return err
			}
			start = false
			continue
		}
		b, _ := l.in.Peek(left(l.in.Buffered()))
		end := bytes.IndexByte(b, '\n')
		n := len(b)
		if end >= 0 {
			b, n = b[:end], end+1
		}
		l.append(stream, b)
		_, _ = l.in.Discard(n)
		size -= int64(n)
		if end >= 0 {
			l.close(stream, whole)
			start = true
		}
	}
	return nil
}

func ended(err error, whole bool) error {
	if err == io.EOF {
		if whole {
			return nil
		}
		return io.ErrUnexpectedEOF
	}
	return err
}

// begin begins a line, unless the one that is open goes on: Docker keeps a long line in pieces of 16 KiB, all with the time of the first one, and puts that time
// before each.
func (l *logReader) begin(stream int, at time.Time, stamped bool) error {
	p := &l.open[stream]
	if p.at != -1 {
		if !stamped || at.Equal(p.stamp) {
			return nil
		}
		// The run before ended without a line's end.
		l.close(stream, false)
	}
	if !l.begun {
		if l.begun = true; !stamped || !at.Equal(l.since) {
			l.skip = 0
		}
	}
	p.stamp = at
	if l.skip > 0 {
		l.skip--
		p.at = skipped
		return nil
	}
	if len(l.out.Lines) >= l.limit || l.room <= 0 {
		l.out.More = true
		return errEnough
	}
	p.at = len(l.out.Lines)
	l.out.Lines = append(l.out.Lines, LogLine{At: at, Stream: [...]string{"stdout", "stderr"}[stream]})
	return nil
}

func (l *logReader) append(stream int, b []byte) {
	p := &l.open[stream]
	if p.at == skipped {
		return
	}
	// Three more, so that a character is not taken apart before it is known where to cut.
	keep := min(len(b), MaxLine+3-len(p.text))
	p.text = append(p.text, b[:keep]...)
	l.room -= keep
}

func (l *logReader) close(stream int, tty bool) {
	p := &l.open[stream]
	if p.at < 0 {
		p.at = -1
		return
	}
	text := p.text
	if tty {
		text = bytes.TrimSuffix(text, []byte{'\r'})
	}
	line := &l.out.Lines[p.at]
	valid := strings.ToValidUTF8(string(text), "\uFFFD")
	line.Text = strings.Clone(clip(valid, MaxLine))
	line.Cut = p.cut || len(valid) > MaxLine
	p.at, p.text, p.cut = -1, p.text[:0], false
}

// end closes what is still open.
func (l *logReader) end() Logs {
	for stream := range l.open {
		l.open[stream].cut = l.unfinished
		l.close(stream, false)
	}
	l.out.Problem = strings.ToValidUTF8(strings.TrimSpace(string(l.problem)), "\uFFFD")
	return l.out
}

// maxStamp is the length of the longest time with the space behind it.
const maxStamp = len("2006-01-02T15:04:05.000000000+07:00 ")

// cutStamp reads the time before an entry, and says how long it is.
func cutStamp(b []byte) (at time.Time, n int, ok bool) {
	space := bytes.IndexByte(b, ' ')
	if space < 0 {
		return time.Time{}, 0, false
	}
	at, err := time.Parse(time.RFC3339Nano, string(b[:space]))
	if err != nil {
		return time.Time{}, 0, false
	}
	return at.UTC(), space + 1, true
}
