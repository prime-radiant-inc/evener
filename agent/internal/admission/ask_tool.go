package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
)

const (
	// AskUserUnavailableErr is returned when execution eligibility changes
	// after ask_user was registered.
	AskUserUnavailableErr = "ask_user unavailable: no interactive user in this session; decide with your best judgment"

	// AskUserAckText confirms posting. The answer arrives as separate input.
	AskUserAckText = "questions posted; answers arrive in the user's reply after your turn ends"
)

// AskHost supplies lock-free Session operations to the ask_user tool handler.
// Implementations own their own locking.
type AskHost interface {
	BeginRetirementMutation(kind string) (release func(), err error)
	Abort(ctx context.Context) error
	HasHumanPartner() bool
	RecordPendingAsk(ctx context.Context, parsed []AskQuestion, argsJSON []byte)
}

// RegisterAskTool registers ask_user when the root session can receive answers,
// and re-checks eligibility at execution time in case configuration changed.
func RegisterAskTool(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, host AskHost, resultToolName string, toolsOnly bool) error {
	def := tool.DefAskUserNamed(resultToolName)
	if toolsOnly {
		// ToolsOnly sessions omit the result tool (communicate), so strip that
		// parenthetical while keeping native LLM sessions byte-identical.
		def.Description = strings.Replace(def.Description, " (`"+resultToolName+"` in the same round still delivers)", "", 1)
	}
	return register(reg, tool.RegisteredTool{
		Definition: def,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			release, err := host.BeginRetirementMutation("question")
			if err != nil {
				return nil, err
			}
			defer release()
			_ = env
			if err := host.Abort(ctx); err != nil {
				return nil, err
			}
			if !host.HasHumanPartner() {
				return nil, errors.New(AskUserUnavailableErr)
			}

			// Args have already been normalized by the registry's ExecuteCall
			// before schema validation, so we can parse directly.
			parsed, err := ParseAskQuestions(args)
			if err != nil {
				return nil, err
			}
			// Cache the arguments the call actually used. A responder can
			// miss an event, and history preserves only the public questions
			// as canonical state.
			argsJSON, err := json.Marshal(args)
			if err != nil {
				return nil, fmt.Errorf("ask_user: marshal arguments: %w", err)
			}
			questions := ProjectAskUserQuestions(args, parsed)
			host.RecordPendingAsk(ctx, parsed, argsJSON)

			return tool.StateResult{Output: AskUserAckText, State: schema.AskUserState{Version: 1, Questions: questions}}, nil
		},
	})
}
