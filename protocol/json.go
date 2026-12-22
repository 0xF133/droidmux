package protocol

import (
	"encoding/json"

	"github.com/apache/fory/go/fory/optional"
)

// ResultPayload JSON view: snake_case fields, data emitted as raw JSON, and
// error_code as a plain string (for REST and operator WebSocket events).
type resultPayloadJSON struct {
	TaskID    string          `json:"task_id"`
	Status    string          `json:"status"`
	Data      json.RawMessage `json:"data"`
	ErrorCode string          `json:"error_code"`
}

func (p ResultPayload) MarshalJSON() ([]byte, error) {
	data := json.RawMessage("null")
	if len(p.Data) > 0 {
		if json.Valid(p.Data) {
			data = json.RawMessage(p.Data)
		} else {
			b, err := json.Marshal(string(p.Data))
			if err != nil {
				return nil, err
			}
			data = b
		}
	}
	return json.Marshal(resultPayloadJSON{
		TaskID:    p.TaskId,
		Status:    p.Status,
		Data:      data,
		ErrorCode: p.ErrorCode.UnwrapOr(""),
	})
}

func (p *ResultPayload) UnmarshalJSON(data []byte) error {
	var v resultPayloadJSON
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	p.TaskId = v.TaskID
	p.Status = v.Status
	p.Data = []byte(v.Data)
	p.ErrorCode = optional.Some(v.ErrorCode)
	return nil
}
