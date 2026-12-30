package toolexec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
)

// CommunicateCall keeps the visible message and its terminal capture together.
// CapturedOutput is nil for absence and json.RawMessage("null") for a bound null.
type CommunicateCall struct {
	Next           string
	Message        string
	EndTurn        bool
	AwaitAnswer    bool
	Reply          string
	StructuredText string
	CapturedOutput any
}

// ParseCommunicate checks the call before any delivery or quiet-yield effects.
func ParseCommunicate(args map[string]any, structuredRequired, canAwaitAnswer bool) (CommunicateCall, error) {
	if _, hasLegacy := args["end_turn"]; hasLegacy {
		if canAwaitAnswer {
			return CommunicateCall{}, errors.New(`communicate no longer takes end_turn; pass next ("send_and_end_turn", "send_and_await_answer", "send_and_continue", or "log_quietly_and_end_turn")`)
		}
		return CommunicateCall{}, errors.New(`communicate no longer takes end_turn; pass next ("send_and_end_turn", "send_and_continue", or "log_quietly_and_end_turn")`)
	}
	next := tool.CommunicateNextSendAndEndTurn
	if rawNext, ok := args["next"]; ok && rawNext != nil {
		s, isString := rawNext.(string)
		if !isString {
			return CommunicateCall{}, errors.New("communicate next must be a string")
		}
		s = strings.TrimSpace(s)
		if s != "" {
			next = s
		}
	}
	if next == tool.CommunicateNextSendAndAwaitAnswer && !canAwaitAnswer {
		return CommunicateCall{}, errors.New(`communicate with next="send_and_await_answer" needs a human partner to answer; this session has none`)
	}
	if !slices.Contains(schema.CommunicateNextValuesWithAwaitAnswer, next) {
		return CommunicateCall{}, fmt.Errorf("unknown communicate next value %q", next)
	}
	message := ""
	if v, ok := args["content"]; ok && v != nil {
		message = strings.TrimSpace(fmt.Sprint(v))
	}
	rawOutput, outputPresent := args["output"]
	originalOutput := normalizeNodeOutput(rawOutput)
	explicitNodeOutput := hasMeaningfulNodeOutput(originalOutput)
	meaningfulOutput := outputPresent
	if !structuredRequired {
		meaningfulOutput = explicitNodeOutput || hasMeaningfulRawOutput(rawOutput)
	}
	if next == tool.CommunicateNextLogQuietlyAndEndTurn {
		if message == "" {
			return CommunicateCall{}, errors.New(`communicate with next="log_quietly_and_end_turn" requires a non-empty content`)
		}
		if meaningfulOutput {
			return CommunicateCall{}, errors.New(`communicate with next="log_quietly_and_end_turn" does not accept output`)
		}
		return CommunicateCall{Next: next, Message: message, EndTurn: true}, nil
	}
	if message == "" {
		if !structuredRequired {
			message = strings.TrimSpace(originalOutput.Message)
		} else if outMap, ok := rawOutput.(map[string]any); ok {
			if outMsg, ok := outMap["message"].(string); ok {
				message = strings.TrimSpace(outMsg)
			}
		}
	}
	if message == "" {
		return CommunicateCall{}, fmt.Errorf("communicate with next=%q requires a non-empty content", next)
	}
	awaitAnswer := next == tool.CommunicateNextSendAndAwaitAnswer
	if awaitAnswer && meaningfulOutput {
		return CommunicateCall{}, errors.New(`communicate with next="send_and_await_answer" does not accept output`)
	}
	endTurn := next == tool.CommunicateNextSendAndEndTurn || awaitAnswer
	if next == tool.CommunicateNextSendAndEndTurn && structuredRequired && !outputPresent {
		return CommunicateCall{}, errors.New("communicate requires output on a final reply with a result schema or allowed decisions")
	}
	effectiveOutput := originalOutput
	if strings.TrimSpace(effectiveOutput.Message) == "" {
		effectiveOutput.Message = message
	}
	resultText := message
	structuredText := canonicalNodeOutputText(effectiveOutput)
	if explicitNodeOutput {
		resultText = structuredText
	}
	var capturedOutput any
	if endTurn && meaningfulOutput {
		capturedOutput = rawOutput
		if capturedOutput == nil && outputPresent {
			capturedOutput = json.RawMessage(`null`)
		}
	}
	return CommunicateCall{
		Next: next, Message: message, EndTurn: endTurn, AwaitAnswer: awaitAnswer,
		Reply: resultText, StructuredText: structuredText, CapturedOutput: capturedOutput,
	}, nil
}

// UnmarshalCommunicateArguments keeps the structured output's numbers exact.
// The registry's ordinary decoder turns every JSON number into float64, which
// rounds an integer outside binary64's exact range before communicate can put
// it in the canonical report packet. Only the output subtree takes
// json.Number; every other argument keeps encoding/json's ordinary types, so
// this does not change the types any other handler or validator sees.
func UnmarshalCommunicateArguments(raw []byte, args *map[string]any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return json.Unmarshal(raw, args)
	}
	outputRaw, present := fields["output"]
	if !present || string(outputRaw) == "null" {
		return json.Unmarshal(raw, args)
	}
	ordinary := map[string]any{}
	if err := json.Unmarshal(raw, &ordinary); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(outputRaw))
	decoder.UseNumber()
	var output any
	if err := decoder.Decode(&output); err != nil {
		return err
	}
	ordinary["output"] = output
	if *args == nil {
		*args = ordinary
	} else {
		maps.Copy(*args, ordinary)
	}
	return nil
}

type nodeOutput struct {
	Decision  string         `json:"decision,omitempty"`
	Message   string         `json:"message"`
	Data      map[string]any `json:"data"`
	Artifacts []string       `json:"artifacts"`
}

func normalizeNodeOutput(raw any) nodeOutput {
	out := nodeOutput{
		Message:   "",
		Data:      map[string]any{},
		Artifacts: []string{},
	}
	if raw == nil {
		return out
	}
	if typed, ok := raw.(nodeOutput); ok {
		if typed.Data == nil {
			typed.Data = map[string]any{}
		}
		if typed.Artifacts == nil {
			typed.Artifacts = []string{}
		}
		return typed
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return out
	}

	if d, ok := m["decision"].(string); ok {
		out.Decision = d
	}
	if msg, ok := m["message"].(string); ok {
		out.Message = msg
	} else if v, ok := m["message"]; ok && v != nil {
		out.Message = fmt.Sprint(v)
	}
	if data, ok := m["data"].(map[string]any); ok {
		out.Data = data
	}
	if arts, ok := m["artifacts"]; ok {
		switch v := arts.(type) {
		case []string:
			out.Artifacts = append([]string{}, v...)
		case []any:
			out.Artifacts = make([]string, 0, len(v))
			for _, a := range v {
				out.Artifacts = append(out.Artifacts, fmt.Sprint(a))
			}
		}
	}
	return out
}

func hasMeaningfulNodeOutput(out nodeOutput) bool {
	return strings.TrimSpace(out.Decision) != "" ||
		strings.TrimSpace(out.Message) != "" ||
		len(out.Data) > 0 ||
		len(out.Artifacts) > 0
}
func hasMeaningfulRawOutput(raw any) bool {
	if raw == nil {
		return false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return true
	}
	for k, v := range m {
		switch k {
		case "decision", "message":
			if strings.TrimSpace(fmt.Sprint(v)) != "" {
				return true
			}
		case "data":
			if data, ok := v.(map[string]any); ok && len(data) == 0 {
				continue
			}
			if v != nil {
				return true
			}
		case "artifacts":
			switch arts := v.(type) {
			case []string:
				if len(arts) > 0 {
					return true
				}
			case []any:
				if len(arts) > 0 {
					return true
				}
			case nil:
			default:
				return true
			}
		default:
			return true
		}
	}
	return false
}

func canonicalNodeOutputText(raw any) string {
	b, err := json.Marshal(normalizeNodeOutput(raw))
	if err != nil {
		return "{}"
	}
	return string(b)
}
