package protocol

import "fmt"

var plaintextCodec = &Codec{}

// Encode validates m and serializes it as a plaintext Fory Xlang binary envelope.
func Encode(m *Envelope) ([]byte, error) {
	return plaintextCodec.Encode(m)
}

// Marshal serializes m as a Fory Xlang binary envelope without validating it.
// Tests and future-version fuzzers use it to craft messages the current
// validator would reject on send.
func Marshal(m *Envelope) ([]byte, error) {
	b, err := getFory().Serialize(m)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return b, nil
}

// Unmarshal decodes a Fory Xlang binary envelope without validating it.
func Unmarshal(data []byte) (*Envelope, error) {
	var m Envelope
	if err := getFory().Deserialize(data, &m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return &m, nil
}

// Decode parses and validates a plaintext Fory Xlang binary envelope. Callers
// should check IsIgnorable(err) and log-and-continue for unknown types and
// newer versions.
func Decode(data []byte) (*Envelope, error) {
	return plaintextCodec.Decode(data)
}

// MarshalPayload serializes a payload message with the shared Fory instance.
func MarshalPayload(v any) ([]byte, error) {
	b, err := getFory().Serialize(v)
	if err != nil {
		return nil, fmt.Errorf("%w: payload: %v", ErrMalformed, err)
	}
	return b, nil
}

// Validate checks the envelope header and the type-specific required payload fields.
func (m *Envelope) Validate() error {
	if err := validateEnvelopeHeader(m); err != nil {
		return err
	}
	return validatePayload(m.Type, m.Payload)
}

func validateEnvelopeHeader(m *Envelope) error {
	if m == nil {
		return fmt.Errorf("%w: envelope", ErrMissingField)
	}
	if m.Version <= 0 {
		return fmt.Errorf("%w: version", ErrMissingField)
	}
	if int(m.Version) > CurrentVersion {
		return fmt.Errorf("%w: %d", ErrUnsupportedVersion, m.Version)
	}
	if m.Type == MessageTypeUnknown {
		return fmt.Errorf("%w: type", ErrMissingField)
	}
	if !m.Type.Valid() {
		return fmt.Errorf("%w: %d", ErrUnknownType, m.Type)
	}
	if m.MsgId == "" {
		return fmt.Errorf("%w: msg_id", ErrMissingField)
	}
	if m.Timestamp <= 0 {
		return fmt.Errorf("%w: timestamp", ErrMissingField)
	}
	if len(m.Payload) == 0 {
		return fmt.Errorf("%w: payload", ErrMissingField)
	}
	return nil
}

// DecodePayload deserializes the envelope payload into dst after validating the message.
func (m *Envelope) DecodePayload(dst any) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if err := getFory().Deserialize(m.Payload, dst); err != nil {
		return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
	}
	return nil
}
