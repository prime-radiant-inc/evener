package schema

import (
	"encoding/json"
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
// canonical `description` wins whenever it is a string — absent and null
// both fall back — the same rule the argument-reading fallback sites apply.
func (o *AskUserOption) UnmarshalJSON(data []byte) error {
	type optionWire struct {
		Label       string  `json:"label"`
		Description *string `json:"description"`
		Detail      string  `json:"detail"`
		Recommended bool    `json:"recommended"`
	}
	var wire optionWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	o.Label = wire.Label
	o.Recommended = wire.Recommended
	if wire.Description != nil {
		o.Description = *wire.Description
		return nil
	}
	o.Description = wire.Detail
	return nil
}

// AskUserQuestion is one question from a pending ask_user call, with full
// option descriptions and the call's optional fields: whether several
// options may be chosen, why the answer matters, and the fallback the
// model would take.
type AskUserQuestion struct {
	Header       string          `json:"header,omitempty"`
	Question     string          `json:"question"`
	MultiSelect  bool            `json:"multi_select,omitempty"`
	Why          string          `json:"why,omitempty"`
	IfUnanswered string          `json:"if_unanswered,omitempty"`
	Options      []AskUserOption `json:"options,omitempty"`
}
