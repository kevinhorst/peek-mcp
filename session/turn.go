package session

import (
	"encoding/json"
	"time"
	"unsafe"

	"github.com/pkg/errors"
)

type FileTouch struct {
	Path  string `json:"path"`
	Write bool   `json:"write"`
}

type ToolCall struct {
	Id        string          `json:"id"`
	Input     json.RawMessage `json:"input"`
	IsError   bool            `json:"is_error"`
	Name      string          `json:"name"`
	Timestamp time.Time       `json:"timestamp"`
}

type ToolResult struct {
	IsError   bool
	ToolUseId string
}

type Turn struct {
	Role         Role          `json:"role"`
	Text         string        `json:"text"`               // may be empty
	Thinking     string        `json:"thinking,omitempty"` // assistant reasoning, may be empty
	Timestamp    time.Time     `json:"timestamp"`
	Meta         *Meta         `json:"meta"`
	RequestId    string        `json:"request_id,omitempty"` // optional
	Usage        *Usage        `json:"usage,omitempty"`      // optional
	Events       []*Event      `json:"-"`                    // signal payload, not serialized
	FileTouches  []*FileTouch  `json:"-"`                    // touched-file signal, not serialized
	FilePath     string        `json:"-"`                    // transcript path, set by the watcher
	PlanFilePath string        `json:"-"`                    // plan signal only, not serialized
	PlanContent  string        `json:"-"`                    // inline plan content from attachment
	CustomTitle  string        `json:"-"`                    // title signal only, not serialized
	PromptId     string        `json:"-"`                    // prompt submission id, not serialized
	StopReason   string        `json:"-"`                    // assistant turn-end signal, not serialized
	SubagentId   string        `json:"-"`                    // subagent signal: routes fold to per-agent stats
	TitleSource  TitleSource   `json:"-"`
	ToolCalls    []*ToolCall   `json:"-"` // tool_use blocks, served by session_get tools
	ToolResults  []*ToolResult `json:"-"` // tool_result signal, sets IsError on the matching call
}

// approximateBytes counts the turn's structs and its texts; events are left out, the session's event buffer keeps them.
func (t *Turn) approximateBytes() uint64 {
	size := uint64(unsafe.Sizeof(*t)) + uint64(len(t.Text)+len(t.Thinking))
	for _, call := range t.ToolCalls {
		size += uint64(unsafe.Sizeof(*call)) + uint64(len(call.Input))
	}
	return size
}

func (t *Turn) toolCallById(toolUseId string) *ToolCall {
	if t == nil {
		return nil
	}

	for _, call := range t.ToolCalls {
		if call.Id == toolUseId {
			return call
		}
	}
	return nil
}

func (t *Turn) IsEventSignal() bool {
	hasPayload := len(t.Events) > 0 || len(t.FileTouches) > 0 || len(t.ToolResults) > 0
	isBare := t.Role == "" && t.PlanFilePath == "" && t.Usage == nil
	return hasPayload && isBare
}

func (t *Turn) IsToolOnly() bool {
	isTextless := t.Text == "" && t.Thinking == ""
	return isTextless && len(t.ToolCalls) > 0
}

func (t *Turn) IsUsageSignal() bool {
	return t.Usage != nil && t.Role == ""
}

func (t *Turn) Validate() error {
	if t == nil {
		return errors.New("Turn.Validate: called on nil")
	}

	if t.Meta == nil {
		return errors.New("Turn.Validate: meta must not be nil")
	}

	// subagent-signal turns carry a session ID plus per-agent events/usage/timestamps
	if t.SubagentId != "" {
		if t.Meta.SessionId == "" {
			return errors.New("Turn.Validate: subagent signal turn requires session ID")
		}
		if t.Usage != nil {
			return errors.Wrap(t.Usage.Validate(), "Turn.Validate")
		}
		return nil
	}

	// plan-signal turns only carry a session ID and plan file path
	if t.PlanFilePath != "" {
		if t.Meta.SessionId == "" {
			return errors.New("Turn.Validate: plan signal turn requires session ID")
		}
		return nil
	}

	// title-signal turns only carry a session ID and title
	if t.CustomTitle != "" {
		if t.Meta.SessionId == "" {
			return errors.New("Turn.Validate: title signal turn requires session ID")
		}
		if t.TitleSource == "" {
			return errors.New("Turn.Validate: title signal turn requires title source")
		}
		return nil
	}

	// event-signal turns only carry a session ID plus events, file touches or tool results
	if t.IsEventSignal() {
		if t.Meta.SessionId == "" {
			return errors.New("Turn.Validate: event signal turn requires session ID")
		}
		return nil
	}

	// usage-signal turns (Codex token_count) only carry a session ID and usage
	if t.IsUsageSignal() {
		if t.Meta.SessionId == "" {
			return errors.New("Turn.Validate: usage signal turn requires session ID")
		}
		return errors.Wrap(t.Usage.Validate(), "Turn.Validate")
	}

	if t.Role != RoleUser && t.Role != RoleAssistant {
		return errors.Errorf("Turn.Validate: role must be \"user\" or \"assistant\": %s", t.Role)
	}

	if t.Timestamp.IsZero() {
		return errors.New("Turn.Validate: timestamp must not be zero")
	}

	if t.Usage != nil {
		if err := t.Usage.Validate(); err != nil {
			return errors.Wrap(err, "Turn.Validate")
		}
	}

	return nil
}
