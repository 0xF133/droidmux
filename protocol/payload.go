package protocol

import (
	"encoding/json"
	"fmt"
)

func validatePayload(t MessageType, payload []byte) error {
	if len(payload) == 0 {
		return fmt.Errorf("%w: payload", ErrMissingField)
	}
	switch t {
	case TypeRegister:
		var p RegisterPayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateRegisterPayload(&p)
	case TypeHeartbeat:
		var p HeartbeatPayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateHeartbeatPayload(&p)
	case TypeTask:
		var p TaskPayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateTaskPayload(&p)
	case TypeResult:
		var p ResultPayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateResultPayload(&p)
	case TypeError:
		var p ErrorPayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateErrorPayload(&p)
	case TypeSessionOpen:
		var p SessionOpenPayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateSessionOpenPayload(&p)
	case TypeSessionData:
		var p SessionDataPayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateSessionDataPayload(&p)
	case TypeSessionClose:
		var p SessionClosePayload
		if err := getFory().Deserialize(payload, &p); err != nil {
			return fmt.Errorf("%w: payload: %v", ErrMalformed, err)
		}
		return validateSessionClosePayload(&p)
	default:
		return fmt.Errorf("%w: %q", ErrUnknownType, t)
	}
}

func validateRegisterPayload(p *RegisterPayload) error {
	if err := requireString("device_id", p.DeviceId); err != nil {
		return err
	}
	// Fory normalizes a missing/empty list<string> to an empty slice, so an
	// empty capability set is valid and indistinguishable from absent.
	if err := requireString("android_version", p.AndroidVersion); err != nil {
		return err
	}
	return requireString("model", p.Model)
}

func validateHeartbeatPayload(p *HeartbeatPayload) error {
	if err := requireString("device_id", p.DeviceId); err != nil {
		return err
	}
	if err := requireString("status", p.Status); err != nil {
		return err
	}
	// last_task_id may be empty before the first task completes; Fory cannot
	// distinguish an absent string from an empty one.
	return nil
}

func validateTaskPayload(p *TaskPayload) error {
	if err := requireString("task_id", p.TaskId); err != nil {
		return err
	}
	if err := requireString("task_type", p.TaskType); err != nil {
		return err
	}
	if len(p.Params) == 0 {
		return fmt.Errorf("%w: params", ErrMissingField)
	}
	if !json.Valid(p.Params) {
		return fmt.Errorf("%w: params must be valid json", ErrMalformed)
	}
	if p.Timeout <= 0 {
		return fmt.Errorf("%w: timeout must be positive", ErrMalformed)
	}
	return nil
}

func validateResultPayload(p *ResultPayload) error {
	if err := requireString("task_id", p.TaskId); err != nil {
		return err
	}
	if err := requireString("status", p.Status); err != nil {
		return err
	}
	if len(p.Data) == 0 {
		return fmt.Errorf("%w: data", ErrMissingField)
	}
	if !json.Valid(p.Data) {
		return fmt.Errorf("%w: data must be valid json", ErrMalformed)
	}
	if p.ErrorCode.IsNone() {
		return fmt.Errorf("%w: error_code", ErrMissingField)
	}
	return nil
}

func validateErrorPayload(p *ErrorPayload) error {
	if err := requireString("code", p.Code); err != nil {
		return err
	}
	if err := requireString("message_text", p.MessageText); err != nil {
		return err
	}
	return requireString("related_msg_id", p.RelatedMsgId)
}

func requireString(field, value string) error {
	if value == "" {
		return fmt.Errorf("%w: %s", ErrMissingField, field)
	}
	return nil
}

func validateSessionOpenPayload(p *SessionOpenPayload) error {
	if err := requireString("session_id", p.SessionId); err != nil {
		return err
	}
	if err := requireString("kind", p.Kind); err != nil {
		return err
	}
	if p.Cols < 0 || p.Cols > 1000 || p.Rows < 0 || p.Rows > 1000 {
		return fmt.Errorf("%w: cols/rows out of range", ErrMalformed)
	}
	return nil
}

func validateSessionDataPayload(p *SessionDataPayload) error {
	if err := requireString("session_id", p.SessionId); err != nil {
		return err
	}
	if len(p.Data) == 0 {
		return fmt.Errorf("%w: data", ErrMissingField)
	}
	return nil
}

func validateSessionClosePayload(p *SessionClosePayload) error {
	return requireString("session_id", p.SessionId)
}
