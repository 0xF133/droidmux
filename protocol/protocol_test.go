package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/apache/fory/go/fory/optional"
)

func mustPayload(t *testing.T, v any) []byte {
	t.Helper()
	b, err := MarshalPayload(v)
	if err != nil {
		t.Fatalf("MarshalPayload(%T): %v", v, err)
	}
	return b
}

func envelopeWithPayload(t *testing.T, typ MessageType, payload any) *Envelope {
	t.Helper()
	return &Envelope{
		Version:   CurrentVersion,
		MsgId:     "msg-1",
		Type:      typ,
		Timestamp: 1700000000,
		Payload:   mustPayload(t, payload),
	}
}

func TestValidMessagesRoundTrip(t *testing.T) {
	tests := []struct {
		name        string
		typ         MessageType
		payload     any
		wantPayload any
	}{
		{
			name: "register",
			typ:  TypeRegister,
			payload: &RegisterPayload{
				DeviceId:       "dev-1",
				Capabilities:   []string{"camera", "sms"},
				AndroidVersion: "14",
				Model:          "Pixel 8",
			},
			wantPayload: &RegisterPayload{
				DeviceId:       "dev-1",
				Capabilities:   []string{"camera", "sms"},
				AndroidVersion: "14",
				Model:          "Pixel 8",
			},
		},
		{
			name: "heartbeat",
			typ:  TypeHeartbeat,
			payload: &HeartbeatPayload{
				DeviceId:   "dev-1",
				Status:     "online",
				LastTaskId: "task-7",
			},
			wantPayload: &HeartbeatPayload{
				DeviceId:   "dev-1",
				Status:     "online",
				LastTaskId: "task-7",
			},
		},
		{
			name: "task",
			typ:  TypeTask,
			payload: &TaskPayload{
				TaskId:   "task-7",
				TaskType: "shell",
				Params:   []byte(`{"cmd":"id"}`),
				Timeout:  30,
			},
			wantPayload: &TaskPayload{
				TaskId:   "task-7",
				TaskType: "shell",
				Params:   []byte(`{"cmd":"id"}`),
				Timeout:  30,
			},
		},
		{
			name: "result",
			typ:  TypeResult,
			payload: &ResultPayload{
				TaskId:    "task-7",
				Status:    "ok",
				Data:      []byte(`{"uid":2000}`),
				ErrorCode: optional.Some(""),
			},
			wantPayload: &ResultPayload{
				TaskId:    "task-7",
				Status:    "ok",
				Data:      []byte(`{"uid":2000}`),
				ErrorCode: optional.Some(""),
			},
		},
		{
			name: "error",
			typ:  TypeError,
			payload: &ErrorPayload{
				Code:         "E_TASK",
				MessageText:  "unknown task",
				RelatedMsgId: "msg-3",
			},
			wantPayload: &ErrorPayload{
				Code:         "E_TASK",
				MessageText:  "unknown task",
				RelatedMsgId: "msg-3",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := envelopeWithPayload(t, tt.typ, tt.payload)
			encoded, err := Encode(env)
			if err != nil {
				t.Fatalf("Encode() error = %v", err)
			}
			decoded, err := Decode(encoded)
			if err != nil {
				t.Fatalf("Decode() error = %v", err)
			}
			if decoded.Version != CurrentVersion {
				t.Errorf("Version = %d, want %d", decoded.Version, CurrentVersion)
			}
			if decoded.Type != tt.typ {
				t.Errorf("Type = %d, want %d", decoded.Type, tt.typ)
			}
			if decoded.MsgId != env.MsgId || decoded.Timestamp != env.Timestamp {
				t.Errorf("header mismatch: %+v", decoded)
			}

			switch tt.typ {
			case TypeRegister:
				var p RegisterPayload
				if err := decoded.DecodePayload(&p); err != nil {
					t.Fatalf("DecodePayload() error = %v", err)
				}
				want := tt.wantPayload.(*RegisterPayload)
				if p.DeviceId != want.DeviceId || p.AndroidVersion != want.AndroidVersion ||
					p.Model != want.Model || !equalStrings(p.Capabilities, want.Capabilities) {
					t.Errorf("register payload = %+v, want %+v", p, want)
				}
			case TypeHeartbeat:
				var p HeartbeatPayload
				if err := decoded.DecodePayload(&p); err != nil {
					t.Fatalf("DecodePayload() error = %v", err)
				}
				want := tt.wantPayload.(*HeartbeatPayload)
				if p != *want {
					t.Errorf("heartbeat payload = %+v, want %+v", p, want)
				}
			case TypeTask:
				var p TaskPayload
				if err := decoded.DecodePayload(&p); err != nil {
					t.Fatalf("DecodePayload() error = %v", err)
				}
				want := tt.wantPayload.(*TaskPayload)
				if p.TaskId != want.TaskId || p.TaskType != want.TaskType ||
					p.Timeout != want.Timeout || !bytes.Equal(p.Params, want.Params) {
					t.Errorf("task payload = %+v, want %+v", p, want)
				}
			case TypeResult:
				var p ResultPayload
				if err := decoded.DecodePayload(&p); err != nil {
					t.Fatalf("DecodePayload() error = %v", err)
				}
				want := tt.wantPayload.(*ResultPayload)
				if p.TaskId != want.TaskId || p.Status != want.Status ||
					!bytes.Equal(p.Data, want.Data) || p.ErrorCode != want.ErrorCode {
					t.Errorf("result payload = %+v, want %+v", p, want)
				}
			case TypeError:
				var p ErrorPayload
				if err := decoded.DecodePayload(&p); err != nil {
					t.Fatalf("DecodePayload() error = %v", err)
				}
				want := tt.wantPayload.(*ErrorPayload)
				if p != *want {
					t.Errorf("error payload = %+v, want %+v", p, want)
				}
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestEmptyCapabilitiesAllowed(t *testing.T) {
	env := envelopeWithPayload(t, TypeRegister, &RegisterPayload{
		DeviceId:       "dev-1",
		Capabilities:   []string{},
		AndroidVersion: "14",
		Model:          "Pixel 8",
	})
	encoded, err := Encode(env)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	var p RegisterPayload
	if err := decoded.DecodePayload(&p); err != nil {
		t.Fatalf("DecodePayload() error = %v", err)
	}
	if len(p.Capabilities) != 0 {
		t.Errorf("Capabilities = %#v, want empty", p.Capabilities)
	}
}

func TestDecodeMalformedBinary(t *testing.T) {
	valid, err := Encode(envelopeWithPayload(t, TypeHeartbeat, &HeartbeatPayload{
		DeviceId: "dev-1", Status: "ok", LastTaskId: "t-1",
	}))
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}

	inputs := []struct {
		name string
		data []byte
	}{
		{"empty", []byte{}},
		{"garbage", []byte("not a fory message")},
		{"json text", []byte(`{"version":1}`)},
		{"truncated", valid[:len(valid)/2]},
	}
	for _, tt := range inputs {
		t.Run(tt.name, func(t *testing.T) {
			env, err := Decode(tt.data)
			if err == nil {
				t.Fatalf("Decode() = %+v, want error", env)
			}
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("Decode() error = %v, want ErrMalformed", err)
			}
			if IsIgnorable(err) {
				t.Errorf("IsIgnorable(%v) = true, want false", err)
			}
		})
	}
}

func TestEnvelopeErrors(t *testing.T) {
	validPayload := mustPayload(t, &HeartbeatPayload{
		DeviceId: "dev-1", Status: "ok", LastTaskId: "t-1",
	})
	makeEnv := func() *Envelope {
		return &Envelope{
			Version:   CurrentVersion,
			MsgId:     "msg-1",
			Type:      TypeHeartbeat,
			Timestamp: 1700000000,
			Payload:   validPayload,
		}
	}

	tests := []struct {
		name      string
		mutate    func(*Envelope)
		wantErr   error
		ignorable bool
	}{
		{"missing version", func(e *Envelope) { e.Version = 0 }, ErrMissingField, false},
		{"negative version", func(e *Envelope) { e.Version = -1 }, ErrMissingField, false},
		{"higher version", func(e *Envelope) { e.Version = CurrentVersion + 1 }, ErrUnsupportedVersion, true},
		{"missing type", func(e *Envelope) { e.Type = MessageTypeUnknown }, ErrMissingField, false},
		{"unknown type", func(e *Envelope) { e.Type = MessageType(99) }, ErrUnknownType, true},
		{"missing msg_id", func(e *Envelope) { e.MsgId = "" }, ErrMissingField, false},
		{"missing timestamp", func(e *Envelope) { e.Timestamp = 0 }, ErrMissingField, false},
		{"negative timestamp", func(e *Envelope) { e.Timestamp = -5 }, ErrMissingField, false},
		{"missing payload", func(e *Envelope) { e.Payload = nil }, ErrMissingField, false},
		{"corrupt payload", func(e *Envelope) { e.Payload = []byte("garbage") }, ErrMalformed, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := makeEnv()
			tt.mutate(env)

			if _, err := Encode(env); err == nil {
				t.Fatal("Encode() succeeded, want error")
			} else if !errors.Is(err, tt.wantErr) {
				t.Errorf("Encode() error = %v, want errors.Is(_, %v)", err, tt.wantErr)
			}

			raw, err := Marshal(env)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			decoded, err := Decode(raw)
			if err == nil {
				t.Fatalf("Decode() = %+v, want error %v", decoded, tt.wantErr)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Decode() error = %v, want errors.Is(_, %v)", err, tt.wantErr)
			}
			if got := IsIgnorable(err); got != tt.ignorable {
				t.Errorf("IsIgnorable(%v) = %v, want %v", err, got, tt.ignorable)
			}
		})
	}
}

func TestPayloadValidation(t *testing.T) {
	tests := []struct {
		name    string
		typ     MessageType
		payload any
		wantErr error
	}{
		{"register missing device_id", TypeRegister, &RegisterPayload{Capabilities: []string{}, AndroidVersion: "14", Model: "m"}, ErrMissingField},
		{"register missing android_version", TypeRegister, &RegisterPayload{DeviceId: "d", Capabilities: []string{}, Model: "m"}, ErrMissingField},
		{"register missing model", TypeRegister, &RegisterPayload{DeviceId: "d", Capabilities: []string{}, AndroidVersion: "14"}, ErrMissingField},
		{"heartbeat missing device_id", TypeHeartbeat, &HeartbeatPayload{Status: "ok", LastTaskId: "t"}, ErrMissingField},
		{"heartbeat missing status", TypeHeartbeat, &HeartbeatPayload{DeviceId: "d", LastTaskId: "t"}, ErrMissingField},
		{"task missing task_id", TypeTask, &TaskPayload{TaskType: "ping", Params: []byte(`{}`), Timeout: 30}, ErrMissingField},
		{"task missing task_type", TypeTask, &TaskPayload{TaskId: "t", Params: []byte(`{}`), Timeout: 30}, ErrMissingField},
		{"task missing params", TypeTask, &TaskPayload{TaskId: "t", TaskType: "ping", Timeout: 30}, ErrMissingField},
		{"task invalid params json", TypeTask, &TaskPayload{TaskId: "t", TaskType: "ping", Params: []byte("{"), Timeout: 30}, ErrMalformed},
		{"task zero timeout", TypeTask, &TaskPayload{TaskId: "t", TaskType: "ping", Params: []byte(`{}`), Timeout: 0}, ErrMalformed},
		{"task negative timeout", TypeTask, &TaskPayload{TaskId: "t", TaskType: "ping", Params: []byte(`{}`), Timeout: -1}, ErrMalformed},
		{"result missing task_id", TypeResult, &ResultPayload{Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some("")}, ErrMissingField},
		{"result missing status", TypeResult, &ResultPayload{TaskId: "t", Data: []byte(`{}`), ErrorCode: optional.Some("")}, ErrMissingField},
		{"result missing data", TypeResult, &ResultPayload{TaskId: "t", Status: "ok", ErrorCode: optional.Some("")}, ErrMissingField},
		{"result invalid data json", TypeResult, &ResultPayload{TaskId: "t", Status: "ok", Data: []byte("{"), ErrorCode: optional.Some("")}, ErrMalformed},
		{"result missing error_code", TypeResult, &ResultPayload{TaskId: "t", Status: "ok", Data: []byte(`{}`)}, ErrMissingField},
		{"error missing code", TypeError, &ErrorPayload{MessageText: "boom", RelatedMsgId: "m"}, ErrMissingField},
		{"error missing message_text", TypeError, &ErrorPayload{Code: "E", RelatedMsgId: "m"}, ErrMissingField},
		{"error missing related_msg_id", TypeError, &ErrorPayload{Code: "E", MessageText: "boom"}, ErrMissingField},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := envelopeWithPayload(t, tt.typ, tt.payload)
			if _, err := Encode(env); err == nil {
				t.Fatal("Encode() succeeded, want error")
			} else if !errors.Is(err, tt.wantErr) {
				t.Errorf("Encode() error = %v, want errors.Is(_, %v)", err, tt.wantErr)
			}

			raw, err := Marshal(env)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if _, err := Decode(raw); err == nil {
				t.Fatal("Decode() succeeded, want error")
			} else if !errors.Is(err, tt.wantErr) {
				t.Errorf("Decode() error = %v, want errors.Is(_, %v)", err, tt.wantErr)
			}
		})
	}
}

func TestPayloadTypeMismatch(t *testing.T) {
	env := &Envelope{
		Version:   CurrentVersion,
		MsgId:     "msg-1",
		Type:      TypeTask,
		Timestamp: 1700000000,
		Payload: mustPayload(t, &RegisterPayload{
			DeviceId: "dev-1", Capabilities: []string{}, AndroidVersion: "14", Model: "m",
		}),
	}
	raw, err := Marshal(env)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if _, err := Decode(raw); err == nil {
		t.Fatal("Decode() succeeded for mismatched payload type")
	} else if !errors.Is(err, ErrMalformed) {
		t.Errorf("Decode() error = %v, want ErrMalformed", err)
	}
}

func TestHeartbeatEmptyLastTaskID(t *testing.T) {
	env := envelopeWithPayload(t, TypeHeartbeat, &HeartbeatPayload{
		DeviceId: "dev-1", Status: "online", LastTaskId: "",
	})
	encoded, err := Encode(env)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	var p HeartbeatPayload
	if err := decoded.DecodePayload(&p); err != nil {
		t.Fatalf("DecodePayload() error = %v", err)
	}
	if p.LastTaskId != "" {
		t.Errorf("LastTaskId = %q, want empty", p.LastTaskId)
	}
}

func TestResultErrorCodeValue(t *testing.T) {
	env := envelopeWithPayload(t, TypeResult, &ResultPayload{
		TaskId: "task-1", Status: "error", Data: []byte(`{}`), ErrorCode: optional.Some("E_FAIL"),
	})
	encoded, err := Encode(env)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	var p ResultPayload
	if err := decoded.DecodePayload(&p); err != nil {
		t.Fatalf("DecodePayload() error = %v", err)
	}
	if p.ErrorCode.UnwrapOr("") != "E_FAIL" {
		t.Errorf("ErrorCode = %q, want E_FAIL", p.ErrorCode.UnwrapOr(""))
	}
}

func TestEncodeNilEnvelope(t *testing.T) {
	if _, err := Encode(nil); !errors.Is(err, ErrMissingField) {
		t.Errorf("Encode(nil) error = %v, want ErrMissingField", err)
	}
}

func TestResultPayloadJSONView(t *testing.T) {
	p := ResultPayload{
		TaskId:    "task-1",
		Status:    "ok",
		Data:      []byte(`{"pong":true}`),
		ErrorCode: optional.Some(""),
	}
	b, err := json.Marshal(&p)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("json.Unmarshal(raw) error = %v", err)
	}
	if raw["task_id"] != "task-1" || raw["status"] != "ok" || raw["error_code"] != "" {
		t.Errorf("marshaled result = %s", b)
	}
	data, ok := raw["data"].(map[string]any)
	if !ok || data["pong"] != true {
		t.Errorf("marshaled data = %v, want decoded JSON object", raw["data"])
	}

	var back ResultPayload
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if back.TaskId != p.TaskId || back.Status != p.Status || string(back.Data) != string(p.Data) || back.ErrorCode != p.ErrorCode {
		t.Errorf("round trip = %+v, want %+v", back, p)
	}
}

func TestCodecEncryption(t *testing.T) {
	codec := NewCodec("shared-passphrase")
	env := envelopeWithPayload(t, TypeTask, &TaskPayload{
		TaskId: "task-1", TaskType: "shell", Params: []byte(`{"cmd":"id"}`), Timeout: 5,
	})

	plainWire, err := Encode(env)
	if err != nil {
		t.Fatalf("Encode plaintext error = %v", err)
	}
	encWire, err := codec.Encode(env)
	if err != nil {
		t.Fatalf("Encode encrypted error = %v", err)
	}
	if bytes.Equal(plainWire, encWire) {
		t.Fatal("encrypted wire equals plaintext wire")
	}

	decoded, err := codec.Decode(encWire)
	if err != nil {
		t.Fatalf("Decode encrypted error = %v", err)
	}
	var task TaskPayload
	if err := decoded.DecodePayload(&task); err != nil {
		t.Fatalf("DecodePayload error = %v", err)
	}
	if task.TaskId != "task-1" || task.TaskType != "shell" || string(task.Params) != `{"cmd":"id"}` || task.Timeout != 5 {
		t.Errorf("decoded task = %+v", task)
	}

	if _, err := Decode(encWire); !errors.Is(err, ErrMalformed) {
		t.Errorf("plaintext Decode of encrypted wire error = %v, want ErrMalformed", err)
	}
	if _, err := NewCodec("wrong-passphrase").Decode(encWire); !errors.Is(err, ErrMalformed) {
		t.Errorf("wrong key Decode error = %v, want ErrMalformed", err)
	}

	tamperedEnv, err := Unmarshal(encWire)
	if err != nil {
		t.Fatal(err)
	}
	tamperedEnv.Payload[len(tamperedEnv.Payload)-1] ^= 0xff
	tamperedWire, err := Marshal(tamperedEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := codec.Decode(tamperedWire); !errors.Is(err, ErrMalformed) {
		t.Errorf("tampered ciphertext error = %v, want ErrMalformed", err)
	}

	tamperedHeader, err := Unmarshal(encWire)
	if err != nil {
		t.Fatal(err)
	}
	tamperedHeader.MsgId = "tampered"
	headerWire, err := Marshal(tamperedHeader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := codec.Decode(headerWire); !errors.Is(err, ErrMalformed) {
		t.Errorf("tampered header error = %v, want ErrMalformed", err)
	}

	newerWire, err := Marshal(&Envelope{
		Version: CurrentVersion + 1, MsgId: "m-v2", Type: TypeHeartbeat, Timestamp: 1, Payload: []byte("x"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := codec.Decode(newerWire); !errors.Is(err, ErrUnsupportedVersion) || !IsIgnorable(err) {
		t.Errorf("newer version error = %v, want ignorable ErrUnsupportedVersion", err)
	}

	unknownWire, err := Marshal(&Envelope{
		Version: CurrentVersion, MsgId: "m-u", Type: MessageType(99), Timestamp: 1, Payload: []byte("x"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := codec.Decode(unknownWire); !errors.Is(err, ErrUnknownType) || !IsIgnorable(err) {
		t.Errorf("unknown type error = %v, want ignorable ErrUnknownType", err)
	}

	if _, err := PlaintextCodec().Decode(plainWire); err != nil {
		t.Errorf("plaintext codec Decode error = %v", err)
	}
}

func TestIsIgnorable(t *testing.T) {
	if IsIgnorable(nil) {
		t.Error("IsIgnorable(nil) = true, want false")
	}
	if IsIgnorable(ErrMissingField) {
		t.Error("IsIgnorable(ErrMissingField) = true, want false")
	}
	if IsIgnorable(ErrMalformed) {
		t.Error("IsIgnorable(ErrMalformed) = true, want false")
	}
	if !IsIgnorable(ErrUnknownType) {
		t.Error("IsIgnorable(ErrUnknownType) = false, want true")
	}
	if !IsIgnorable(ErrUnsupportedVersion) {
		t.Error("IsIgnorable(ErrUnsupportedVersion) = false, want true")
	}
}
