package terminals

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// ClientFrame is a parsed browser-to-server WebSocket JSON frame (compatible with qits-landing-app TerminalSocket).
type ClientFrame struct {
	Type string
	Data string
	Cols int
	Rows int
}

// ParseClientFrame parses one JSON text frame from xterm.js, returning nil if unreadable.
func ParseClientFrame(raw []byte) *ClientFrame {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "data":
		data, ok := m["data"].(string)
		if !ok {
			return nil
		}
		return &ClientFrame{Type: "data", Data: data}
	case "resize":
		cols := clampDim(m["cols"], 80, 1, 500)
		rows := clampDim(m["rows"], 24, 1, 200)
		return &ClientFrame{Type: "resize", Cols: cols, Rows: rows}
	default:
		return nil
	}
}

func clampDim(v any, def, minVal, maxVal int) int {
	f, ok := v.(float64)
	if !ok {
		return def
	}
	n := int(f)
	if n < minVal || n > maxVal {
		return def
	}
	return n
}

// ServeWebSocket verifies Origin, upgrades to WebSocket with subprotocol qits.bearer,
// replays scrollback, and bridges JSON data/resize frames to the live terminal session.
func (m *Manager) ServeWebSocket(w http.ResponseWriter, r *http.Request, id, domain string) {
	if !OriginAllowed(r, domain) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin strictly verified above.
		Subprotocols:       []string{auth.WebSocketBearerMarker},
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(512 << 10)

	sink := &wsSink{conn: conn, writeTimeout: m.writeTimeout}
	handle := m.Attach(id, sink, func(exitCode int) {
		if sink.IsOpen() {
			sink.Write("\r\n\x1b[33m[terminal exited (code " + strconv.Itoa(exitCode) + ")]\x1b[0m\r\n")
			sink.Close(websocket.StatusNormalClosure, "terminal exited")
		}
	})
	if handle == nil {
		sink.Write("\r\n\x1b[33m[this terminal is no longer running]\x1b[0m\r\n")
		sink.Close(websocket.StatusNormalClosure, "no such terminal")
		return
	}
	defer handle.Detach()

	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(m.pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-ticker.C:
				pctx, cancel := context.WithTimeout(context.Background(), m.writeTimeout)
				err := conn.Ping(pctx)
				cancel()
				if err != nil {
					return
				}
			}
		}
	}()

	for {
		typ, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		frame := ParseClientFrame(data)
		if frame == nil {
			continue
		}
		switch frame.Type {
		case "data":
			if !handle.Input(r.Context(), []byte(frame.Data)) {
				return
			}
		case "resize":
			handle.Resize(frame.Cols, frame.Rows)
		}
	}
}

type wsSink struct {
	conn         *websocket.Conn
	writeTimeout time.Duration
	mu           sync.Mutex
	closed       bool
}

func (s *wsSink) Write(data string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), s.writeTimeout)
	err := s.conn.Write(ctx, websocket.MessageText, []byte(data))
	cancel()
	if err != nil {
		s.Close(websocket.StatusInternalError, "write timed out")
	}
}

func (s *wsSink) IsOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed
}

func (s *wsSink) Close(code websocket.StatusCode, reason string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	_ = s.conn.Close(code, reason)
}
