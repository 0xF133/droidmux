package protocol

import (
	"errors"
	"testing"
	"time"
)

func sessionEnvelope(t *testing.T, typ MessageType, payload any) *Envelope {
	t.Helper()
	raw, err := MarshalPayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	return &Envelope{
		Version: CurrentVersion, MsgId: "session-test", Type: typ,
		Timestamp: time.Now().Unix(), Payload: raw,
	}
}

func TestSessionPayloadRoundTrip(t *testing.T) {
	open := &SessionOpenPayload{SessionId: "s-1", Kind: "shell", Cols: 120, Rows: 40}
	env := sessionEnvelope(t, TypeSessionOpen, open)
	data, err := Encode(env)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	var gotOpen SessionOpenPayload
	if err := decoded.DecodePayload(&gotOpen); err != nil {
		t.Fatalf("DecodePayload open: %v", err)
	}
	if gotOpen != *open {
		t.Fatalf("open = %+v, want %+v", gotOpen, open)
	}

	dataEnv := sessionEnvelope(t, TypeSessionData, &SessionDataPayload{SessionId: "s-1", Data: []byte("ls\n")})
	wire, err := Encode(dataEnv)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	var gotData SessionDataPayload
	if err := decoded.DecodePayload(&gotData); err != nil {
		t.Fatal(err)
	}
	if gotData.SessionId != "s-1" || string(gotData.Data) != "ls\n" {
		t.Fatalf("data = %+v", gotData)
	}

	closeEnv := sessionEnvelope(t, TypeSessionClose, &SessionClosePayload{SessionId: "s-1", Reason: "exit", ExitCode: 7})
	wire, err = Encode(closeEnv)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	var gotClose SessionClosePayload
	if err := decoded.DecodePayload(&gotClose); err != nil {
		t.Fatal(err)
	}
	if gotClose.ExitCode != 7 || gotClose.Reason != "exit" {
		t.Fatalf("close = %+v", gotClose)
	}
}

func TestSessionPayloadValidation(t *testing.T) {
	cases := []struct {
		name string
		env  *Envelope
		want error
	}{
		{"open missing session", sessionEnvelope(t, TypeSessionOpen, &SessionOpenPayload{Kind: "shell"}), ErrMissingField},
		{"open missing kind", sessionEnvelope(t, TypeSessionOpen, &SessionOpenPayload{SessionId: "s"}), ErrMissingField},
		{"open bad size", sessionEnvelope(t, TypeSessionOpen, &SessionOpenPayload{SessionId: "s", Kind: "shell", Cols: 5000}), ErrMalformed},
		{"data missing session", sessionEnvelope(t, TypeSessionData, &SessionDataPayload{Data: []byte("x")}), ErrMissingField},
		{"data empty", sessionEnvelope(t, TypeSessionData, &SessionDataPayload{SessionId: "s"}), ErrMissingField},
		{"close missing session", sessionEnvelope(t, TypeSessionClose, &SessionClosePayload{Reason: "x"}), ErrMissingField},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.env.Validate(); !errors.Is(err, tc.want) {
				t.Fatalf("Validate = %v, want %v", err, tc.want)
			}
		})
	}
	// Unknown future message types stay ignorable.
	if IsIgnorable(ErrUnknownType) != true {
		t.Fatal("ErrUnknownType should be ignorable")
	}
}
