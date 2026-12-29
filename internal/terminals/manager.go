package terminals

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

// SocketPathPrefix is the literal WebSocket path prefix advertised in Terminal.socketPath.
const SocketPathPrefix = "/nodes/api/terminals/"

// Default operational bounds.
const (
	DefaultMaxPerNode          = 4
	DefaultMaxGlobal           = 16
	DefaultScrollbackBytes     = 64 << 10
	DefaultIdleTimeout         = 15 * time.Minute
	DefaultLingerTimeout       = 30 * time.Second
	DefaultStartTimeout        = 20 * time.Second
	DefaultGlancesStartTimeout = 2 * time.Minute
	DefaultWriteTimeout        = 5 * time.Second
	DefaultPingInterval        = 30 * time.Second
	agentPingInterval          = 20 * time.Second
	agentCloseWriteGrace       = 250 * time.Millisecond
	agentCloseReadGrace        = 1 * time.Second
	maxFrameData               = 32 << 10
)

// Sentinel errors translated by nodes/server into API refusals.
var (
	ErrLimitReached = errors.New("terminal limit reached")
	ErrUnavailable  = errors.New("terminal unavailable")
	ErrUnknown      = errors.New("unknown terminal")
)

// OutputSink receives valid UTF-8 terminal output frames.
type OutputSink interface {
	Write(data string)
	IsOpen() bool
}

// Handle is an attached browser client's control handle on a live session.
type Handle struct {
	session *Session
	sink    OutputSink
	onExit  func(int)
}

func (h *Handle) Input(ctx context.Context, data []byte) bool {
	return h.session.WriteInput(ctx, data)
}
func (h *Handle) Resize(cols, rows int) { h.session.Resize(cols, rows) }
func (h *Handle) Detach()               { h.session.detach(h) }

// OpenRequest describes a terminal to open on a node.
type OpenRequest struct {
	ID        string
	NodeID    string
	NodeName  string
	Kind      apigen.TerminalKind
	Container *apigen.TerminalContainer
	Shell     *string
	Wanted    apigen.WantedTerminal
	CreatedBy string
}

// Options configure a Manager. Zero fields use defaults.
type Options struct {
	MaxPerNode          int
	MaxGlobal           int
	ScrollbackBytes     int
	IdleTimeout         time.Duration
	LingerTimeout       time.Duration
	StartTimeout        time.Duration
	GlancesStartTimeout time.Duration
	WriteTimeout        time.Duration
	PingInterval        time.Duration
	Now                 func() time.Time
	Log                 *slog.Logger
}

// Manager holds all pending and live terminal sessions in memory.
type Manager struct {
	maxPerNode          int
	maxGlobal           int
	scrollbackBytes     int
	idleTimeout         time.Duration
	lingerTimeout       time.Duration
	startTimeout        time.Duration
	glancesStartTimeout time.Duration
	writeTimeout        time.Duration
	pingInterval        time.Duration
	now                 func() time.Time
	log                 *slog.Logger

	mu              sync.Mutex
	sessions        map[string]*Session      // live sessions by id
	pending         map[string]*Session      // sessions waiting for agent connect/ready by id
	reservedNode    map[string]int           // in-flight reservations per node
	reservedTotal   int                      // in-flight reservations globally
	glancesStarting map[string]chan struct{} // per-node concurrent GLANCES gate
}

// NewManager creates a Manager with defaults applied.
func NewManager(o Options) *Manager {
	if o.MaxPerNode <= 0 {
		o.MaxPerNode = DefaultMaxPerNode
	}
	if o.MaxGlobal <= 0 {
		o.MaxGlobal = DefaultMaxGlobal
	}
	if o.ScrollbackBytes <= 0 {
		o.ScrollbackBytes = DefaultScrollbackBytes
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	if o.LingerTimeout <= 0 {
		o.LingerTimeout = DefaultLingerTimeout
	}
	if o.StartTimeout <= 0 {
		o.StartTimeout = DefaultStartTimeout
	}
	if o.GlancesStartTimeout <= 0 {
		o.GlancesStartTimeout = DefaultGlancesStartTimeout
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = DefaultWriteTimeout
	}
	if o.PingInterval <= 0 {
		o.PingInterval = DefaultPingInterval
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Manager{
		maxPerNode:          o.MaxPerNode,
		maxGlobal:           o.MaxGlobal,
		scrollbackBytes:     o.ScrollbackBytes,
		idleTimeout:         o.IdleTimeout,
		lingerTimeout:       o.LingerTimeout,
		startTimeout:        o.StartTimeout,
		glancesStartTimeout: o.GlancesStartTimeout,
		writeTimeout:        o.WriteTimeout,
		pingInterval:        o.PingInterval,
		now:                 o.Now,
		log:                 o.Log,
		sessions:            map[string]*Session{},
		pending:             map[string]*Session{},
		reservedNode:        map[string]int{},
		glancesStarting:     map[string]chan struct{}{},
	}
}

// Session is one pending or live terminal session bridged to an agent stream.
type Session struct {
	id        string
	nodeID    string
	nodeName  string
	kind      apigen.TerminalKind
	container *apigen.TerminalContainer
	shell     *string
	wanted    apigen.WantedTerminal
	createdAt time.Time
	createdBy string
	scrollMax int
	now       func() time.Time
	log       *slog.Logger
	onRemove  func(id string)

	toAgent      chan Frame
	closing      chan struct{}
	closeOnce    sync.Once
	resizeNotify chan struct{}
	readyCh      chan struct{}
	readyOnce    sync.Once
	readyErr     error

	mu           sync.Mutex
	connected    bool // agent HTTP stream has attached
	sinks        map[*Handle]struct{}
	scrollback   []byte
	lastActivity time.Time
	lastDetached time.Time
	pendingCols  int
	pendingRows  int
	resizeDirty  bool
	closed       bool
	exited       bool
	exitCode     int
	opened       bool
	openedAt     time.Time
	closedLogged bool
	closeReason  string
	closedBy     string
}

// View returns the API representation of the session.
func (s *Session) View() apigen.Terminal {
	s.mu.Lock()
	attached := len(s.sinks)
	s.mu.Unlock()
	var ctr *apigen.TerminalContainer
	if s.container != nil {
		c := *s.container
		ctr = &c
	}
	var sh *string
	if s.shell != nil {
		v := *s.shell
		sh = &v
	}
	return apigen.Terminal{
		ID:              s.id,
		Node:            s.nodeName,
		NodeID:          s.nodeID,
		Kind:            s.kind,
		Container:       ctr,
		Shell:           sh,
		CreatedAt:       s.createdAt,
		CreatedBy:       s.createdBy,
		AttachedClients: int32(attached),
		SocketPath:      SocketPathPrefix + s.id,
	}
}

func (s *Session) containerRef() string {
	if s.container != nil {
		return s.container.ID
	}
	return ""
}

func (s *Session) shellName() string {
	if s.shell != nil {
		return *s.shell
	}
	return ""
}

func (s *Session) signalReady(err error) {
	s.readyOnce.Do(func() {
		s.readyErr = err
		close(s.readyCh)
	})
}

func (s *Session) markOpened() bool {
	s.mu.Lock()
	now := s.now().UTC()
	s.opened = true
	s.openedAt = now
	alreadyDone := s.exited || s.closed
	reason, closedBy, exitCode := s.closeReason, s.closedBy, s.exitCode
	shouldLogClose := false
	if alreadyDone && !s.closedLogged {
		s.closedLogged = true
		shouldLogClose = true
	}
	s.mu.Unlock()

	s.log.Info("terminal opened",
		"terminal", s.id,
		"kind", s.kind.String(),
		"node", s.nodeName,
		"nodeId", s.nodeID,
		"container", s.containerRef(),
		"shell", s.shellName(),
		"by", s.createdBy,
	)
	if shouldLogClose {
		s.emitClosed(reason, closedBy, exitCode, 0)
	}
	return !alreadyDone
}

func (s *Session) emitClosed(reason, closedBy string, exitCode int, dur time.Duration) {
	if dur < 0 {
		dur = 0
	}
	s.log.Info("terminal closed",
		"terminal", s.id,
		"kind", s.kind.String(),
		"node", s.nodeName,
		"nodeId", s.nodeID,
		"container", s.containerRef(),
		"by", s.createdBy,
		"closedBy", closedBy,
		"reason", reason,
		"exitCode", exitCode,
		"duration", dur,
	)
}

// WriteInput splits data into chunks of at most maxFrameData and queues every chunk for the agent
// with backpressure (never silently dropping bytes mid-paste). Returns false if the session closes
// or ctx is cancelled.
func (s *Session) WriteInput(ctx context.Context, data []byte) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.exited || s.closed {
		s.mu.Unlock()
		return false
	}
	s.lastActivity = s.now().UTC()
	s.mu.Unlock()

	for len(data) > 0 {
		chunk := data
		if len(chunk) > maxFrameData {
			chunk = data[:maxFrameData]
		}
		cp := make([]byte, len(chunk))
		copy(cp, chunk)
		select {
		case s.toAgent <- Frame{Kind: FrameData, Payload: cp}:
		case <-s.closing:
			return false
		case <-ctx.Done():
			return false
		}
		data = data[len(chunk):]
	}
	return true
}

// Resize stores the latest pending terminal dimensions and wakes the agent writer without blocking.
// Rapid resizes coalesce so the agent always receives the final dimensions.
func (s *Session) Resize(cols, rows int) {
	s.mu.Lock()
	if s.exited || s.closed {
		s.mu.Unlock()
		return
	}
	s.lastActivity = s.now().UTC()
	s.pendingCols = cols
	s.pendingRows = rows
	s.resizeDirty = true
	s.mu.Unlock()
	select {
	case s.resizeNotify <- struct{}{}:
	default:
	}
}

func (s *Session) takeResize() (cols, rows int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.resizeDirty {
		return 0, 0, false
	}
	s.resizeDirty = false
	return s.pendingCols, s.pendingRows, true
}

func (s *Session) broadcast(text string) {
	s.mu.Lock()
	s.lastActivity = s.now().UTC()
	s.scrollback = append(s.scrollback, text...)
	if len(s.scrollback) > s.scrollMax && s.scrollMax > 0 {
		s.scrollback = trimToRuneStart(s.scrollback[len(s.scrollback)-s.scrollMax:])
	}
	targets := make([]*Handle, 0, len(s.sinks))
	for h := range s.sinks {
		targets = append(targets, h)
	}
	s.mu.Unlock()
	for _, h := range targets {
		if h.sink.IsOpen() {
			h.sink.Write(text)
		}
	}
}

func (s *Session) attach(sink OutputSink, onExit func(int)) *Handle {
	s.mu.Lock()
	if s.exited || s.closed {
		s.mu.Unlock()
		return nil
	}
	h := &Handle{session: s, sink: sink, onExit: onExit}
	s.sinks[h] = struct{}{}
	s.lastActivity = s.now().UTC()
	s.lastDetached = time.Time{}
	replay := string(s.scrollback)
	s.mu.Unlock()
	if replay != "" && sink.IsOpen() {
		sink.Write(replay)
	}
	return h
}

func (s *Session) detach(h *Handle) {
	s.mu.Lock()
	delete(s.sinks, h)
	if len(s.sinks) == 0 {
		s.lastDetached = s.now().UTC()
	}
	s.mu.Unlock()
}

func (s *Session) terminate(reason, closedBy string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.closeReason == "" {
		s.closeReason = reason
		s.closedBy = closedBy
	}
	targets := make([]*Handle, 0, len(s.sinks))
	for h := range s.sinks {
		targets = append(targets, h)
	}
	s.sinks = map[*Handle]struct{}{}
	logClose := s.opened && !s.closedLogged
	var dur time.Duration
	if logClose {
		s.closedLogged = true
		dur = s.now().UTC().Sub(s.openedAt)
	}
	logReason, logClosedBy, logExitCode := s.closeReason, s.closedBy, s.exitCode
	s.mu.Unlock()

	s.closeOnce.Do(func() { close(s.closing) })
	if logClose {
		s.emitClosed(logReason, logClosedBy, logExitCode, dur)
	}
	for _, h := range targets {
		if h.onExit != nil {
			go h.onExit(0)
		}
	}
}

func (s *Session) finish(exitCode int, reason string) {
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return
	}
	s.exited = true
	s.exitCode = exitCode
	if s.closeReason == "" {
		s.closeReason = reason
	}
	targets := make([]*Handle, 0, len(s.sinks))
	for h := range s.sinks {
		targets = append(targets, h)
	}
	s.sinks = map[*Handle]struct{}{}
	logClose := s.opened && !s.closedLogged
	var dur time.Duration
	if logClose {
		s.closedLogged = true
		dur = s.now().UTC().Sub(s.openedAt)
	}
	logReason, logClosedBy := s.closeReason, s.closedBy
	s.mu.Unlock()

	s.closeOnce.Do(func() { close(s.closing) })
	if logClose {
		s.emitClosed(logReason, logClosedBy, exitCode, dur)
	}
	for _, h := range targets {
		if h.onExit != nil {
			go h.onExit(exitCode)
		}
	}
	if s.onRemove != nil {
		s.onRemove(s.id)
	}
}

// WantedFor returns terminals for nodeID that are still waiting for the agent to open its stream.
func (m *Manager) WantedFor(nodeID string) []apigen.WantedTerminal {
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []*Session
	for _, s := range m.pending {
		s.mu.Lock()
		connected := s.connected
		s.mu.Unlock()
		if s.nodeID == nodeID && !connected {
			list = append(list, s)
		}
	}
	if len(list) == 0 {
		return nil
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].createdAt.Equal(list[j].createdAt) {
			return list[i].id < list[j].id
		}
		return list[i].createdAt.Before(list[j].createdAt)
	})
	out := make([]apigen.WantedTerminal, 0, len(list))
	for _, s := range list {
		out = append(out, s.wanted)
	}
	return out
}

// Open registers a new terminal session (or returns the live GLANCES session for req.NodeID),
// wakes the node's wanted list, and waits until the agent starts the PTY or fails.
func (m *Manager) Open(ctx context.Context, req OpenRequest, wake func()) (apigen.Terminal, bool, error) {
	m.mu.Lock()
	for req.Kind == apigen.TerminalKindGlances {
		if existing := m.liveGlancesLocked(req.NodeID); existing != nil {
			m.mu.Unlock()
			return existing.View(), false, nil
		}
		starting := m.glancesStarting[req.NodeID]
		if starting == nil {
			break
		}
		m.mu.Unlock()
		select {
		case <-starting:
		case <-ctx.Done():
			return apigen.Terminal{}, false, ctx.Err()
		}
		m.mu.Lock()
	}

	nodeCount := m.reservedNode[req.NodeID]
	for _, s := range m.sessions {
		if s.nodeID == req.NodeID {
			nodeCount++
		}
	}
	if nodeCount >= m.maxPerNode {
		m.mu.Unlock()
		return apigen.Terminal{}, false, fmt.Errorf("%w: node already has %d open terminals", ErrLimitReached, m.maxPerNode)
	}
	if len(m.sessions)+m.reservedTotal >= m.maxGlobal {
		m.mu.Unlock()
		return apigen.Terminal{}, false, fmt.Errorf("%w: global limit of %d open terminals reached", ErrLimitReached, m.maxGlobal)
	}

	now := m.now().UTC().Truncate(time.Microsecond)
	sess := &Session{
		id:           req.ID,
		nodeID:       req.NodeID,
		nodeName:     req.NodeName,
		kind:         req.Kind,
		container:    req.Container,
		shell:        req.Shell,
		wanted:       req.Wanted,
		createdAt:    now,
		createdBy:    req.CreatedBy,
		scrollMax:    m.scrollbackBytes,
		now:          m.now,
		log:          m.log,
		onRemove:     m.remove,
		toAgent:      make(chan Frame, 64),
		closing:      make(chan struct{}),
		resizeNotify: make(chan struct{}, 1),
		readyCh:      make(chan struct{}),
		sinks:        map[*Handle]struct{}{},
		lastActivity: now,
		lastDetached: now,
		exitCode:     -1,
	}

	m.reservedTotal++
	m.reservedNode[req.NodeID]++
	m.pending[sess.id] = sess
	var glancesDone chan struct{}
	if req.Kind == apigen.TerminalKindGlances {
		glancesDone = make(chan struct{})
		m.glancesStarting[req.NodeID] = glancesDone
	}
	m.mu.Unlock()

	settle := func(ok bool) {
		m.mu.Lock()
		m.reservedTotal--
		if m.reservedNode[req.NodeID]--; m.reservedNode[req.NodeID] <= 0 {
			delete(m.reservedNode, req.NodeID)
		}
		delete(m.pending, sess.id)
		if ok {
			sess.mu.Lock()
			alive := !sess.exited && !sess.closed
			sess.mu.Unlock()
			if alive {
				m.sessions[sess.id] = sess
			}
		}
		if glancesDone != nil {
			delete(m.glancesStarting, req.NodeID)
			close(glancesDone)
		}
		m.mu.Unlock()
	}

	if wake != nil {
		wake()
	}

	timeout := m.startTimeout
	if req.Kind == apigen.TerminalKindGlances {
		timeout = m.glancesStartTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-sess.readyCh:
		if sess.readyErr != nil {
			settle(false)
			if wake != nil {
				wake()
			}
			return apigen.Terminal{}, false, fmt.Errorf("%w: %s", ErrUnavailable, sess.readyErr.Error())
		}
		stillLive := sess.markOpened()
		settle(stillLive)
		return sess.View(), true, nil
	case <-timer.C:
		settle(false)
		sess.terminate("timeout", "")
		if wake != nil {
			wake()
		}
		if req.Kind == apigen.TerminalKindGlances {
			return apigen.Terminal{}, false, fmt.Errorf("%w: the glances terminal did not start in time: the image may still be loading on the node, try again", ErrUnavailable)
		}
		return apigen.Terminal{}, false, fmt.Errorf("%w: the agent did not start the terminal in time", ErrUnavailable)
	case <-ctx.Done():
		settle(false)
		sess.terminate("cancelled", "")
		if wake != nil {
			wake()
		}
		return apigen.Terminal{}, false, ctx.Err()
	}
}

func (m *Manager) liveGlancesLocked(nodeID string) *Session {
	for _, s := range m.sessions {
		if s.nodeID == nodeID && s.kind == apigen.TerminalKindGlances {
			return s
		}
	}
	return nil
}

// HandleAgentStream serves POST /nodes/api/agent/terminals/{terminal} for the authenticated nodeID.
// Returns false if no pending terminal matches (caller writes 404).
func (m *Manager) HandleAgentStream(w http.ResponseWriter, r *http.Request, nodeID, terminalID string, wake func()) bool {
	m.mu.Lock()
	sess := m.pending[terminalID]
	if sess == nil || sess.nodeID != nodeID {
		m.mu.Unlock()
		return false
	}
	sess.mu.Lock()
	if sess.connected || sess.closed {
		sess.mu.Unlock()
		m.mu.Unlock()
		return false
	}
	sess.connected = true
	sess.mu.Unlock()
	m.mu.Unlock()

	if wake != nil {
		wake() // drop from WantedList now that the agent has connected
	}

	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex() // succeeds on HTTP/1.1; ignored on HTTP/2 where full-duplex is native

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	done := make(chan struct{})
	writerDone := make(chan struct{})
	closeWatcherDone := make(chan struct{})

	// Watch sess.closing so a blocked w.Write (e.g. HTTP/2 flow control full during a massive
	// paste into a non-reading PTY) unblocks within agentCloseWriteGrace and the handler can
	// return and reset the stream to wake the agent.
	go func() {
		defer close(closeWatcherDone)
		select {
		case <-sess.closing:
			_ = rc.SetWriteDeadline(time.Now().Add(agentCloseWriteGrace))
		case <-done:
			return
		case <-r.Context().Done():
			return
		}
	}()

	// Control -> Agent writer goroutine.
	// Always checks sess.closing with priority so FrameClose is delivered even when toAgent is full.
	writeAndFlush := func(kind byte, payload []byte) bool {
		if err := WriteFrame(w, kind, payload); err != nil {
			_ = rc.SetReadDeadline(time.Now())
			return false
		}
		if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			_ = rc.SetReadDeadline(time.Now())
			return false
		}
		return true
	}
	sendClose := func() {
		if !writeAndFlush(FrameClose, nil) {
			return
		}
		// Bound how long we wait for FrameExit in case the agent's control reader is blocked
		// behind a saturated PTY input queue while FrameClose fit into the transport buffer.
		_ = rc.SetReadDeadline(time.Now().Add(agentCloseReadGrace))
	}
	go func() {
		defer close(writerDone)
		ticker := time.NewTicker(agentPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sess.closing:
				sendClose()
				return
			default:
			}
			select {
			case <-sess.closing:
				sendClose()
				return
			case <-done:
				return
			case <-r.Context().Done():
				return
			case <-sess.resizeNotify:
				select {
				case <-sess.closing:
					sendClose()
					return
				default:
				}
				if cols, rows, ok := sess.takeResize(); ok {
					if !writeAndFlush(FrameResize, EncodeResize(cols, rows)) {
						return
					}
				}
			case f := <-sess.toAgent:
				select {
				case <-sess.closing:
					sendClose()
					return
				default:
				}
				if !writeAndFlush(f.Kind, f.Payload) {
					return
				}
			case <-ticker.C:
				select {
				case <-sess.closing:
					sendClose()
					return
				default:
				}
				if !writeAndFlush(FramePing, nil) {
					return
				}
			}
		}
	}()

	finishIO := func() {
		close(done)
		<-closeWatcherDone
		<-writerDone
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})
	}

	// Agent -> Control reader loop.
	var pendingUTF8 []byte
	exitCode := -1
	for {
		frame, err := ReadFrame(r.Body)
		if err != nil {
			sess.signalReady(errors.New("agent stream ended before terminal started"))
			break
		}
		switch frame.Kind {
		case FrameReady:
			sess.signalReady(nil)
		case FrameError:
			msg := strings.TrimSpace(string(frame.Payload))
			if msg == "" {
				msg = "agent failed to start terminal"
			}
			sess.signalReady(errors.New(msg))
			finishIO()
			sess.finish(-1, "error")
			return true
		case FrameData:
			if len(frame.Payload) > 0 {
				var chunk string
				chunk, pendingUTF8 = splitUTF8(append(pendingUTF8, frame.Payload...))
				if chunk != "" {
					sess.broadcast(chunk)
				}
			}
		case FrameExit:
			if len(pendingUTF8) > 0 {
				sess.broadcast(strings.ToValidUTF8(string(pendingUTF8), "\uFFFD"))
				pendingUTF8 = nil
			}
			if code, ok := DecodeExit(frame.Payload); ok {
				exitCode = code
			} else {
				exitCode = 0
			}
			finishIO()
			sess.finish(exitCode, "exited")
			return true
		case FramePing:
		}
	}

	if len(pendingUTF8) > 0 {
		sess.broadcast(strings.ToValidUTF8(string(pendingUTF8), "\uFFFD"))
	}
	finishIO()
	sess.finish(exitCode, "agent-disconnected")
	return true
}

// List returns all live terminals (optionally filtered to nodeID) sorted by createdAt asc.
func (m *Manager) List(nodeID string) []apigen.Terminal {
	m.mu.Lock()
	out := make([]apigen.Terminal, 0, len(m.sessions))
	for _, s := range m.sessions {
		if nodeID != "" && s.nodeID != nodeID {
			continue
		}
		out = append(out, s.View())
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// Get returns a live session by id.
func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	return s, ok
}

// Attach joins a live session and replays its scrollback buffer.
func (m *Manager) Attach(id string, sink OutputSink, onExit func(int)) *Handle {
	s, ok := m.Get(id)
	if !ok {
		return nil
	}
	return s.attach(sink, onExit)
}

// Close terminates a live session immediately. Returns false if unknown.
func (m *Manager) Close(id, closedBy string) bool {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if !ok {
		return false
	}
	s.terminate("closed", closedBy)
	return true
}

func (m *Manager) remove(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
}

// Reap closes idle or unattached-past-linger sessions.
func (m *Manager) Reap(now time.Time) {
	type expiredSession struct {
		session *Session
		reason  string
	}
	m.mu.Lock()
	var expired []expiredSession
	for _, s := range m.sessions {
		s.mu.Lock()
		attached := len(s.sinks)
		lastAct := s.lastActivity
		lastDet := s.lastDetached
		s.mu.Unlock()
		if attached == 0 && !lastDet.IsZero() && m.lingerTimeout > 0 && now.Sub(lastDet) >= m.lingerTimeout {
			expired = append(expired, expiredSession{session: s, reason: "linger"})
			continue
		}
		if m.idleTimeout > 0 && now.Sub(lastAct) >= m.idleTimeout {
			expired = append(expired, expiredSession{session: s, reason: "idle"})
		}
	}
	for _, e := range expired {
		delete(m.sessions, e.session.id)
	}
	m.mu.Unlock()
	for _, e := range expired {
		e.session.terminate(e.reason, "")
	}
}

// RunReaper periodically reaps idle and lingered sessions until ctx ends.
func (m *Manager) RunReaper(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.Reap(m.now().UTC())
		}
	}
}

// CloseAll terminates every live and pending session during shutdown.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	all := make([]*Session, 0, len(m.sessions)+len(m.pending))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	for _, s := range m.pending {
		all = append(all, s)
	}
	m.sessions = map[string]*Session{}
	m.pending = map[string]*Session{}
	m.mu.Unlock()
	for _, s := range all {
		s.signalReady(errors.New("control service shutting down"))
		s.terminate("shutdown", "")
	}
}

// splitUTF8 splits b into a valid UTF-8 string ending on a rune boundary and any incomplete
// trailing sequence (at most utf8.UTFMax-1 bytes). Invalid bytes are replaced with U+FFFD so
// browsers never abort the WebSocket with RFC 6455 1007.
func splitUTF8(b []byte) (string, []byte) {
	cut := len(b)
	for i := len(b) - 1; i >= 0 && i >= len(b)-(utf8.UTFMax-1); i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				cut = i
			}
			break
		}
	}
	var rest []byte
	if cut < len(b) {
		rest = append([]byte(nil), b[cut:]...)
	}
	return strings.ToValidUTF8(string(b[:cut]), "\uFFFD"), rest
}

// trimToRuneStart drops leading continuation bytes left by trimming a scrollback buffer.
func trimToRuneStart(b []byte) []byte {
	for i := 0; i < len(b) && i < utf8.UTFMax; i++ {
		if utf8.RuneStart(b[i]) {
			return b[i:]
		}
	}
	return b
}
