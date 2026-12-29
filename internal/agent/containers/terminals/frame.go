// Package terminals runs interactive EXEC and GLANCES terminal sessions on the node for the
// control service, carrying them over the docker agent's existing outbound HTTP/2 connection.
// Nothing new listens on the node.
package terminals

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxPayload is the maximum size of a single binary terminal frame payload.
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

// Frame is one decoded binary frame on the agent <-> control terminal stream.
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

// EncodeExit encodes an exit code for FrameExit.
func EncodeExit(code int) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(code)))
	return b[:]
}

// DecodeResize decodes cols and rows from a FrameResize payload.
func DecodeResize(payload []byte) (cols, rows int, ok bool) {
	if len(payload) != 4 {
		return 0, 0, false
	}
	cols = int(binary.BigEndian.Uint16(payload[0:2]))
	rows = int(binary.BigEndian.Uint16(payload[2:4]))
	return cols, rows, cols > 0 && rows > 0
}
