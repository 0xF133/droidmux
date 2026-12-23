package protocol

import "errors"

// CurrentVersion is the protocol version implemented by this package.
const CurrentVersion = 1

// Convenience aliases for the generated MessageType enum values.
const (
	TypeRegister  = MessageTypeRegister
	TypeHeartbeat = MessageTypeHeartbeat
	TypeTask      = MessageTypeTask
	TypeResult    = MessageTypeResult
	TypeError     = MessageTypeError

	TypeSessionOpen  = MessageTypeSessionOpen
	TypeSessionData  = MessageTypeSessionData
	TypeSessionClose = MessageTypeSessionClose
)

// Valid reports whether t is a message type known to this package. Session
// types are additive extensions of v1; peers that do not know them treat them
// as ignorable unknown types.
func (t MessageType) Valid() bool {
	switch t {
	case TypeRegister, TypeHeartbeat, TypeTask, TypeResult, TypeError,
		TypeSessionOpen, TypeSessionData, TypeSessionClose:
		return true
	default:
		return false
	}
}

var (
	// ErrMalformed indicates undecodable binary data or a field with an invalid value.
	ErrMalformed = errors.New("protocol: malformed message")
	// ErrMissingField indicates a required envelope or payload field is absent or empty.
	ErrMissingField = errors.New("protocol: missing required field")
	// ErrUnsupportedVersion indicates a message whose version is newer than this package.
	ErrUnsupportedVersion = errors.New("protocol: unsupported version")
	// ErrUnknownType indicates a message type not defined by this package.
	ErrUnknownType = errors.New("protocol: unknown message type")
)

// IsIgnorable reports whether err represents a message the receiver must
// silently ignore while keeping the connection alive: unknown message types
// and versions newer than CurrentVersion.
func IsIgnorable(err error) bool {
	return errors.Is(err, ErrUnsupportedVersion) || errors.Is(err, ErrUnknownType)
}
