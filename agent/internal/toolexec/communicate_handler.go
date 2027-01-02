package toolexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// ErrQuietYieldWithoutWake is returned when a session without a quiet-yield
// capability attempts log_quietly_and_end_turn.
var ErrQuietYieldWithoutWake = errors.New("nothing can wake this turn. Start the work or arm a watch before yielding, or send your final reply with the result tool")

// CommunicateConfig holds immutable registration-time settings for the result
// tool handler.
type CommunicateConfig struct {
	ResultToolName      string
	ReservedToolName    string
	NativeWebSearch     bool
	MemoryToolsStripped bool
	ToolNameMap         map[string]string
	CanAwaitAnswer      bool
	OutputBound         bool
	TurnEndsProcess     bool
	SupportsQuietYield  bool
	NoticeHeading       string
}

// CommunicateHost supplies lock-free Session callbacks to the communicate
// handler. Implementations own their own locking.
type CommunicateHost interface {
	Abort(ctx context.Context) error
	CanQuietlyYield(ctx context.Context) error
	FinishQuietYield(ctx context.Context) (inbox []string, keys map[int][]string, commentary string)
	Deliver(ctx context.Context, call CommunicateCall) error
	PostUpdate(ctx context.Context, message string) *DelegateUpdateDelivery
	CaptureTerminal(ctx context.Context, call CommunicateCall) (accepted bool, inbox []string, keys map[int][]string, runningJobIDs []string, stopPending bool)
}

// ValidateResultToolName checks that resultToolName does not collide with an
// already-registered tool, provider-native web search, a wire alias, the
// reserved ask tool name, or a stripped memory_ prefix.
func ValidateResultToolName(reg *tool.Registry, cfg CommunicateConfig) error {
	resultToolName := cfg.ResultToolName
	if resultToolName == tool.DefaultResultToolName {
		return nil
	}
	if reg.Get(resultToolName) != nil {
		return fmt.Errorf("cannot use result tool name %q: an Evener tool of that name is already registered; choose a different --result-tool-name", resultToolName)
	}
	if cfg.NativeWebSearch && resultToolName == "web_search" {
		return fmt.Errorf("cannot use result tool name %q: the provider's own web search tool uses that name for this profile; choose a different --result-tool-name", resultToolName)
	}
	for canonical, wire := range cfg.ToolNameMap {
		if wire == resultToolName && reg.Get(canonical) != nil {
			return fmt.Errorf("cannot use result tool name %q: it is this session's provider-visible name for Evener's %q tool; choose a different --result-tool-name", resultToolName, canonical)
		}
	}
	if cfg.ReservedToolName != "" && resultToolName == cfg.ReservedToolName {
		return fmt.Errorf("cannot use result tool name %q: that name is reserved for the ask_user question tool; choose a different --result-tool-name", resultToolName)
	}
	if cfg.MemoryToolsStripped && strings.HasPrefix(resultToolName, "memory_") {
		return fmt.Errorf("cannot use result tool name %q: this session has no memory namespace, so every memory_-prefixed tool name is removed; choose a different --result-tool-name", resultToolName)
	}
	return nil
}

// RegisterCommunicateTool binds the seeded or default result tool to one name.
// Register it last among intrinsic tools to catch both local and provider
// name collisions.
func RegisterCommunicateTool(reg *tool.Registry, cfg CommunicateConfig, host CommunicateHost) error {
	if err := ValidateResultToolName(reg, cfg); err != nil {
		return err
	}
	resultToolName := cfg.ResultToolName
	// communicate is the only user-facing message channel.
	// Profile overrides live on the canonical communicate definition, even when
	// this session renames the result tool. Adopt it before assigning the name so
	// output-schema replacement and allowed decisions survive the rename.
	resultToolDef := tool.DefCommunicateNamed(resultToolName)
	if existing := reg.Get(tool.DefaultResultToolName); existing != nil {
		resultToolDef = existing.Definition
		resultToolDef.Name = resultToolName
	}
	if cfg.CanAwaitAnswer {
		// The registry's copy validates the model's arguments, so it must
		// advertise send_and_await_answer too; the tool-definition rebuild
		// adapts the same value idempotently.
		resultToolDef = tool.WithCommunicateAwaitAnswer(resultToolDef)
	}
	_, defaultEnvelope := UnboundDefaultCommunicateEnvelope(resultToolDef, cfg.OutputBound)
	structuredRequired := !defaultEnvelope
	if err := reg.Register(tool.RegisteredTool{
		Definition:             resultToolDef,
		OmitIntent:             true,
		CommunicateOutputBound: cfg.OutputBound,
		UnmarshalArgs:          UnmarshalCommunicateArguments,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			if err := host.Abort(ctx); err != nil {
				return nil, err
			}
			call, err := ParseCommunicate(args, structuredRequired, cfg.CanAwaitAnswer)
			if err != nil {
				return nil, err
			}
			if err := host.Abort(ctx); err != nil {
				return nil, err
			}
			if call.Next == tool.CommunicateNextLogQuietlyAndEndTurn {
				if !cfg.SupportsQuietYield {
					return nil, ErrQuietYieldWithoutWake
				}
				if err := host.CanQuietlyYield(ctx); err != nil {
					return nil, err
				}
				inbox, inboxKeys, commentary := host.FinishQuietYield(ctx)
				verdict := CommunicateVerdict{
					Next: call.Next, Accepted: true, Inbox: inbox,
					QuietNote: schema.NormalizeQuietNote(call.Message),
				}
				output, state := verdict.Encode()
				state.QuietCommentary = commentary
				return tool.StateResult{Output: output, State: state, SchemaDisclosures: InboxSchemaSpans(output, inbox, inboxKeys, cfg.NoticeHeading)}, nil
			}

			if err := host.Deliver(ctx, call); err != nil {
				// The transcript refused the entry (a poisoned or closed
				// writer, or a served session failing closed): nothing
				// announced it, so the model must not be told it succeeded.
				return nil, err
			}

			// A delegate's send_and_continue message is an update for its parent.
			// The message is already in this transcript, so delivery never
			// fails the call; the result says where the update stands.
			verdict := CommunicateVerdict{Next: call.Next, Accepted: !call.EndTurn, Inbox: []string{}}
			if !call.EndTurn {
				verdict.Update = host.PostUpdate(ctx, call.Message)
			}

			var inboxKeys map[int][]string
			var stopPending bool
			if call.EndTurn {
				var runningJobIDs []string
				verdict.Accepted, verdict.Inbox, inboxKeys, runningJobIDs, stopPending = host.CaptureTerminal(ctx, call)
				verdict.RunningJobIDs = runningJobIDs
				verdict.TurnEndsProcess = cfg.TurnEndsProcess
			}

			output, state := verdict.Encode()
			state.BoundaryPending = stopPending
			return tool.StateResult{Output: output, State: state, SchemaDisclosures: InboxSchemaSpans(output, verdict.Inbox, inboxKeys, cfg.NoticeHeading)}, nil
		},
	}); err != nil {
		if resultToolName != tool.DefaultResultToolName {
			return fmt.Errorf("cannot use result tool name %q: %w; choose a different --result-tool-name", resultToolName, err)
		}
		return err
	}
	reg.SetResultToolName(resultToolName)
	if resultToolName != tool.DefaultResultToolName {
		// Drop the profile placeholder only after adopting its definition
		// and registering the new name. A second name would have no handler.
		reg.Remove(tool.DefaultResultToolName)
	}
	return nil
}

// InboxSchemaSpans locates each deferred-tool schema item inside its own
// trusted inbox entry before clipping. An identical item in a different entry
// can never satisfy the returned byte range.
func InboxSchemaSpans(output string, inbox []string, keys map[int][]string, noticeHeading string) []tool.SchemaDisclosureSpan {
	if len(keys) == 0 {
		return nil
	}
	const inboxField = `,"inbox":`
	_, rest, ok := strings.Cut(output, inboxField)
	if !ok {
		return nil
	}
	array := len(output) - len(rest)
	dec := json.NewDecoder(strings.NewReader(output[array:]))
	_, _ = dec.Token() // opening bracket of the array we just marshaled
	var spans []tool.SchemaDisclosureSpan
	remaining := len(keys)
	for i := range inbox {
		if remaining == 0 {
			break
		}
		var entry json.RawMessage
		if err := dec.Decode(&entry); err != nil {
			break
		}
		if len(keys[i]) == 0 {
			continue
		}
		remaining--
		items := toolcatalog.NoticeSchemaItems(inbox[i], noticeHeading)
		if len(items) != len(keys[i]) {
			continue
		}
		start := array + int(dec.InputOffset()) - len(entry)
		from := 0
		for j, item := range items {
			encoded, _ := json.Marshal(string(item))
			itemText := encoded[1 : len(encoded)-1]
			at := bytes.Index(entry[from:], itemText)
			if at < 0 {
				break
			}
			at += from
			from = at + len(itemText)
			spans = append(spans, tool.SchemaDisclosureSpan{Key: keys[i][j], Start: start + at, End: start + from})
		}
	}
	return spans
}

// QuietCompanionText collects distinct trimmed text runs from content and
// joins non-empty runs with blank lines so companion prose split across tool
// calls or other non-text parts is not concatenated directly. Metadata-only
// reasoning parts leave a text run unbroken, matching internal/apptranscript.
func QuietCompanionText(content []llm.ContentPart) string {
	var runs []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
			runs = append(runs, trimmed)
		}
		cur.Reset()
	}
	for _, part := range content {
		if part.Kind == llm.ContentText {
			cur.WriteString(part.Text)
			continue
		}
		if apptranscript.MetadataOnlyResponsesReasoning(part) {
			continue
		}
		flush()
	}
	flush()
	return strings.Join(runs, "\n\n")
}
