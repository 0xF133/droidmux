// Package tunnel implements the layer-3 reverse tunnel: a device makes an
// outbound WebSocket connection to the tunnel server, which multiplexes public
// TCP connections through it to a local target (for example an ADB daemon).
package tunnel

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// Version is the current tunnel subprotocol version. Version 1 remains
	// accepted for compatibility (no flow control).
	Version             = 2
	MinSupportedVersion = 1
	HandshakePath       = "/ws/tunnel"

	FrameOpen   byte = 1
	FrameData   byte = 2
	FrameClose  byte = 3
	FrameWindow byte = 4

	// DefaultWindow is the per-stream, per-direction flow-control window.
	DefaultWindow = 256 << 10
	// MaxDataChunk bounds a single DATA frame payload in v2.
	MaxDataChunk = 64 << 10
	// MaxStreams bounds concurrent streams per tunnel session.
	MaxStreams = 256

	MaxFrameBytes   = MaxDataChunk
	frameHeaderSize = 5
)

// NegotiateVersion returns the highest mutually supported version, or 0.
func NegotiateVersion(client int) int {
	if client < MinSupportedVersion || client > Version {
		return 0
	}
	return client
}

var ErrInvalidFrame = errors.New("tunnel: invalid frame")

// Hello is the first WebSocket text message sent by the client.
type Hello struct {
	Version  int    `json:"version"`
	TunnelID string `json:"tunnel_id"`
	Token    string `json:"token,omitempty"`
}

// HelloAck is the server's JSON response to Hello.
type HelloAck struct {
	Version int    `json:"version"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// EncodeWindow encodes a WINDOW credit increment as a 4-byte payload.
func EncodeWindow(credit int) []byte {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, uint32(credit))
	return buf
}

// DecodeWindow decodes a WINDOW payload.
func DecodeWindow(payload []byte) (int, error) {
	if len(payload) != 4 {
		return 0, ErrInvalidFrame
	}
	n := binary.BigEndian.Uint32(payload)
	if n == 0 {
		return 0, ErrInvalidFrame
	}
	return int(n), nil
}

// Frame is one binary tunnel frame:
//
//	+------+------------------+-------------------+
//	| type | stream_id (BE32) | payload           |
//	+------+------------------+-------------------+
type Frame struct {
	Type     byte
	StreamID uint32
	Payload  []byte
}

func EncodeFrame(f Frame) []byte {
	frame := make([]byte, frameHeaderSize+len(f.Payload))
	frame[0] = f.Type
	binary.BigEndian.PutUint32(frame[1:frameHeaderSize], f.StreamID)
	copy(frame[frameHeaderSize:], f.Payload)
	return frame
}

func DecodeFrame(data []byte) (Frame, error) {
	if len(data) < frameHeaderSize {
		return Frame{}, fmt.Errorf("%w: short frame (%d bytes)", ErrInvalidFrame, len(data))
	}
	typ := data[0]
	if typ != FrameOpen && typ != FrameData && typ != FrameClose && typ != FrameWindow {
		return Frame{}, fmt.Errorf("%w: unknown type %d", ErrInvalidFrame, typ)
	}
	payload := data[frameHeaderSize:]
	if len(payload) > MaxFrameBytes {
		return Frame{}, fmt.Errorf("%w: payload too large (%d bytes)", ErrInvalidFrame, len(payload))
	}
	return Frame{
		Type:     typ,
		StreamID: binary.BigEndian.Uint32(data[1:frameHeaderSize]),
		Payload:  payload,
	}, nil
}
