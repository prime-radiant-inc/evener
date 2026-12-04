package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// AskUserState is the canonical public content of a successfully executed ask_user call.
// Only the validated executor writes it, never a reconstruction from sent arguments.
type AskUserState struct {
	Version   int               `json:"version"`
	Questions []AskUserQuestion `json:"questions"`
}

// AskUserOption is a validated public option, including its full description.
type AskUserOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// UnmarshalJSON decodes one option. Ask state recorded before the
// 2026-12-04 rename serializes options with the old `detail` key; the
// canonical `description` wins whenever it is a string, the same rule the
// argument-reading fallback sites apply.
func (o *AskUserOption) UnmarshalJSON(data []byte) error {
	type optionWire struct {
		Label       string          `json:"label"`
		Description json.RawMessage `json:"description"`
		Detail      string          `json:"detail"`
		Recommended bool            `json:"recommended"`
	}
	var wire optionWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	o.Label = wire.Label
	o.Recommended = wire.Recommended
	if raw := bytes.TrimSpace(wire.Description); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		var description string
		if err := json.Unmarshal(raw, &description); err != nil {
			return fmt.Errorf("ask_user option description: %w", err)
		}
		o.Description = description
		return nil
	}
	o.Description = wire.Detail
	return nil
}

// AskUserQuestion is one question from a pending ask_user call, with full
// option detail and the call's optional fields: whether several options may
// be chosen, why the answer matters, and the fallback the model would take.
type AskUserQuestion struct {
	Header       string          `json:"header,omitempty"`
	Question     string          `json:"question"`
	MultiSelect  bool            `json:"multi_select,omitempty"`
	Why          string          `json:"why,omitempty"`
	IfUnanswered string          `json:"if_unanswered,omitempty"`
	Options      []AskUserOption `json:"options,omitempty"`
}
