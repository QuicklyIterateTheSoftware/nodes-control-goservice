// Package terminals manages interactive terminal sessions (EXEC and GLANCES) on the control
// service, bridging browser WebSockets to outbound binary frame streams opened by each node's
// docker agent.
package terminals

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxPayload is the maximum payload size of a single binary frame.
const MaxPayload = 64 << 10

// Binary frame kinds on the agent <-> control terminal stream.
// Wire format: [kind: 1 byte][length: 4 bytes big-endian uint32][payload: length bytes].
const (
	FrameReady  byte = 0x01 // agent -> control: PTY started and live (empty payload)
	FrameData   byte = 0x02 // bidirectional: raw PTY bytes
	FrameResize byte = 0x03 // control -> agent: cols uint16 BE, rows uint16 BE
	FrameExit   byte = 0x04 // agent -> control: exit code int32 BE
	FrameError  byte = 0x05 // agent -> control: UTF-8 error message
	FrameClose  byte = 0x06 // control -> agent: terminate session (empty payload)
	FramePing   byte = 0x07 // bidirectional: keepalive (empty payload)
)

// ErrFrameTooLarge is returned when a frame declares a payload larger than MaxPayload.
var ErrFrameTooLarge = errors.New("terminal frame exceeds maximum payload size")

// Frame is one decoded binary frame.
type Frame struct {
	Kind    byte
	Payload []byte
}

// WriteFrame writes one binary frame to w.
func WriteFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > MaxPayload {
		return ErrFrameTooLarge
	}
	var hdr [5]byte
	hdr[0] = kind
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// ReadFrame reads one binary frame from r.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxPayload {
		return Frame{}, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, n)
	}
	var payload []byte
	if n > 0 {
		payload = make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return Frame{}, err
		}
	}
	return Frame{Kind: hdr[0], Payload: payload}, nil
}

// EncodeResize encodes cols and rows into a FrameResize payload.
func EncodeResize(cols, rows int) []byte {
	var b [4]byte
	binary.BigEndian.PutUint16(b[0:2], uint16(cols))
	binary.BigEndian.PutUint16(b[2:4], uint16(rows))
	return b[:]
}

// DecodeExit decodes the exit code from a FrameExit payload.
func DecodeExit(payload []byte) (int, bool) {
	if len(payload) != 4 {
		return 0, false
	}
	return int(int32(binary.BigEndian.Uint32(payload[0:4]))), true
}
