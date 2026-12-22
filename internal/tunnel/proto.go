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
	Version       = 1
	HandshakePath = "/ws/tunnel"

	FrameOpen  byte = 1
	FrameData  byte = 2
	FrameClose byte = 3

	MaxFrameBytes   = 1 << 20
	frameHeaderSize = 5
)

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
	if typ != FrameOpen && typ != FrameData && typ != FrameClose {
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
