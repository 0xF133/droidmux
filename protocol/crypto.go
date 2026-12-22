package protocol

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strconv"
)

const pskDomain = "droidmux-psk-v1:"

// Codec applies optional AES-256-GCM payload encryption to protocol envelopes.
// When one or more non-empty PSKs are configured, Envelope.Payload carries
// nonce(12B) || ciphertext+tag and the envelope header is bound as AAD.
// Multiple keys support rolling rotation: the first key encrypts, all keys are
// tried when decrypting.
type Codec struct {
	aeads []cipher.AEAD
}

func NewCodec(psk string) *Codec {
	if psk == "" {
		return &Codec{}
	}
	return NewCodecKeys(psk)
}

// NewCodecKeys builds a codec with the first non-empty key as the primary
// encryption key; all unique non-empty keys are accepted for decryption.
func NewCodecKeys(keys ...string) *Codec {
	seen := make(map[string]struct{}, len(keys))
	aeads := make([]cipher.AEAD, 0, len(keys))
	for _, psk := range keys {
		if psk == "" {
			continue
		}
		if _, dup := seen[psk]; dup {
			continue
		}
		seen[psk] = struct{}{}
		aeads = append(aeads, mustAEAD(psk))
	}
	if len(aeads) == 0 {
		return &Codec{}
	}
	return &Codec{aeads: aeads}
}

func mustAEAD(psk string) cipher.AEAD {
	sum := sha256.Sum256([]byte(pskDomain + psk))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}

func PlaintextCodec() *Codec { return &Codec{} }

func (c *Codec) Encrypted() bool { return c != nil && len(c.aeads) > 0 }

func (c *Codec) Encode(m *Envelope) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if !c.Encrypted() {
		return Marshal(m)
	}
	blob, err := seal(c.aeads[0], m.Payload, envelopeAAD(m))
	if err != nil {
		return nil, fmt.Errorf("%w: encrypt: %v", ErrMalformed, err)
	}
	wire := *m
	wire.Payload = blob
	return Marshal(&wire)
}

func (c *Codec) Decode(data []byte) (*Envelope, error) {
	m, err := Unmarshal(data)
	if err != nil {
		return nil, err
	}
	if err := validateEnvelopeHeader(m); err != nil {
		return nil, err
	}
	if c.Encrypted() {
		aad := envelopeAAD(m)
		var plain []byte
		ok := false
		for _, aead := range c.aeads {
			if p, err := open(aead, m.Payload, aad); err == nil {
				plain = p
				ok = true
				break
			}
		}
		if !ok {
			return nil, fmt.Errorf("%w: decrypt", ErrMalformed)
		}
		m.Payload = plain
	}
	if err := validatePayload(m.Type, m.Payload); err != nil {
		return nil, err
	}
	return m, nil
}

func seal(aead cipher.AEAD, plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plaintext, aad), nil
}

func open(aead cipher.AEAD, blob, aad []byte) ([]byte, error) {
	if len(blob) < aead.NonceSize() {
		return nil, errors.New("ciphertext too short")
	}
	nonce, ciphertext := blob[:aead.NonceSize()], blob[aead.NonceSize():]
	return aead.Open(nil, nonce, ciphertext, aad)
}

func envelopeAAD(m *Envelope) []byte {
	b := make([]byte, 0, 32+len(m.MsgId))
	b = strconv.AppendInt(b, int64(m.Version), 10)
	b = append(b, '|')
	b = append(b, m.MsgId...)
	b = append(b, '|')
	b = strconv.AppendInt(b, int64(m.Type), 10)
	b = append(b, '|')
	b = strconv.AppendInt(b, m.Timestamp, 10)
	return b
}
