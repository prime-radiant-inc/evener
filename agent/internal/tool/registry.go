package tool

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// toolIntentDescription is the shared guidance for the intent parameter the
// registry appends to every work tool's schema. The enforcement lives in the
// WIRE schema's required list (WithIntentParameterRequired, applied at the
// advertise edge), not in this prose and not in the registry's validation
// schema — models drop an optional-looking rationale exactly where the hub's
// row grammar wants it most (plain file reads), but a missing rationale must
// not fail at dispatch, where the retry breaker would park repeated
// legacy-shaped calls.
const toolIntentDescription = "Verb-first gerund stating goal and expected outcome."

// MaxToolArgumentBytes caps the size of a tool call's raw argument payload
// before it is parsed, so a runaway generation can't push a multi-hundred-KB
// blob through JSON unmarshaling and schema validation for no useful reason.
// This must stay above agent/jobs.go's maxPersistedStructuredResultJSONBytes
// (1MB) — that constant governs how large a communicate structured-result
// payload may legitimately be before it's gracefully dropped at persistence
// time, and a lower registry-level cap would hard-reject the tool call
// before it ever reached that graceful path. (Cross-package constant:
// agent/internal/tool cannot import agent to derive this by reference, so
// keep the two values in sync by comment.)
const MaxToolArgumentBytes = 2 * 1024 * 1024

// ValidateRawArguments rejects raw tool argument bytes that must never reach a
// lossy JSON decode or an allocation-heavy schema path. Callers return this
// bounded diagnostic directly to keep all prevalidation paths consistent.
func ValidateRawArguments(arguments []byte) error {
	if len(arguments) > MaxToolArgumentBytes {
		return fmt.Errorf("tool arguments too large: %d bytes exceeds the %d byte limit", len(arguments), MaxToolArgumentBytes)
	}
	if !utf8.Valid(arguments) {
		return errors.New("invalid tool arguments JSON: input is not valid UTF-8")
	}
	return nil
}

// dispatchArguments converts the call's single parsed argument value into the
// map dispatch handlers receive, exactly as decoding the body with
// encoding/json would: numbers become float64 and the root is an object (or
// nil, which dispatch treats as no arguments). ok is false when the value is
// not an object or holds a number json.Unmarshal would refuse, so the caller
// falls back to the tool's own decoder and keeps its diagnostic.
//
// The conversion rewrites the parsed tree in place. The tree belongs to this
// dispatch: the semantic fingerprint has already read it and leaves it
// untouched, and nothing else retains it.
func dispatchArguments(parsed parsedArguments) (map[string]any, bool) {
	if !parsed.ok {
		return nil, false
	}
	if parsed.value == nil {
		return map[string]any{}, true
	}
	args, ok := parsed.value.(map[string]any)
	if !ok || !numbersAsFloat64(args) {
		return nil, false
	}
	return args, true
}

// numbersAsFloat64 replaces every json.Number reachable from v with the float64
// encoding/json would have produced, and reports false when a number is outside
// the range encoding/json accepts.
func numbersAsFloat64(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		for key, value := range x {
			converted, ok := numbersAsFloat64Value(value)
			if !ok {
				return false
			}
			x[key] = converted
		}
	case []any:
		for i, value := range x {
			converted, ok := numbersAsFloat64Value(value)
			if !ok {
				return false
			}
			x[i] = converted
		}
	}
	return true
}

// numbersAsFloat64Value returns the value encoding/json would have placed at
// one position: a number becomes its float64, and a nested container is
// converted in place and returned unchanged.
func numbersAsFloat64Value(v any) (any, bool) {
	if number, ok := v.(json.Number); ok {
		f, err := number.Float64()
		if err != nil {
			return nil, false
		}
		return f, true
	}
	return v, numbersAsFloat64(v)
}

// ctxIntentKey is the context key carrying a tool call's `intent` argument
// past the registry's strip point (see ExecuteCall): handlers that want it —
// the shell tool, stamping it onto the job record — read it with IntentFromContext.
type ctxIntentKey struct{}

// IntentFromContext returns the tool call's `intent` argument threaded onto
// ctx by the registry, or "" when the call carried none. It exists so a
// handler can still see intent after the registry removed it from args.
func IntentFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	intent, _ := ctx.Value(ctxIntentKey{}).(string)
	return intent
}

func WithIntentParameter(td llm.ToolDefinition) llm.ToolDefinition {
	params := CloneSchemaMap(td.Parameters)
	if params == nil {
		params = map[string]any{"type": "object"}
	}
	if params["type"] != nil && params["type"] != "object" {
		td.Parameters = params
		return td
	}
	params["type"] = "object"
	props, _ := params["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		params["properties"] = props
	}
	if _, exists := props["intent"]; !exists {
		props["intent"] = map[string]any{
			"type":        "string",
			"description": toolIntentDescription,
		}
	}
	td.Parameters = params
	return td
}

// WithIntentParameterRequired advertises a work tool's intent argument as
// REQUIRED: it composes WithIntentParameter (so the property-injection block
// lives in exactly one place and the advertised property can never diverge
// from the one the registry validates against) and then lists intent in the
// required list of the already-cloned parameters. It is for the advertise
// edge only (agent's wireToolDef and rebuildToolDefsCache): the registry
// compiles its dispatch-validation schema from the plain WithIntentParameter
// form at Register time, where intent stays optional — a model that omits the
// rationale must not fail at dispatch, or the retry breaker would park its
// repeated legacy-shaped calls. Element type is preserved ([]string stays
// []string, []any stays []any); an absent list becomes []string like the
// builtin builders emit.
func WithIntentParameterRequired(td llm.ToolDefinition) llm.ToolDefinition {
	td = WithIntentParameter(td)
	params := td.Parameters
	if params["type"] != nil && params["type"] != "object" {
		return td
	}
	switch required := params["required"].(type) {
	case []string:
		params["required"] = appendRequiredField(required, "intent")
	case []any:
		params["required"] = appendRequiredFieldAny(required, "intent")
	default:
		params["required"] = []string{"intent"}
	}
	td.Parameters = params
	return td
}

func appendRequiredField(values []string, field string) []string {
	if slices.Contains(values, field) {
		return values
	}
	return append(values, field)
}

func appendRequiredFieldAny(values []any, field string) []any {
	for _, value := range values {
		if s, ok := value.(string); ok && s == field {
			return values
		}
	}
	return append(values, field)
}

func WithoutIntentParameter(td llm.ToolDefinition) llm.ToolDefinition {
	params := CloneSchemaMap(td.Parameters)
	props, _ := params["properties"].(map[string]any)
	if props != nil {
		delete(props, "intent")
	}
	switch required := params["required"].(type) {
	case []string:
		params["required"] = removeRequiredField(required, "intent")
	case []any:
		params["required"] = removeRequiredFieldAny(required, "intent")
	}
	td.Parameters = params
	return td
}

func removeRequiredField(values []string, field string) []string {
	out := values[:0]
	for _, value := range values {
		if value != field {
			out = append(out, value)
		}
	}
	return out
}

func removeRequiredFieldAny(values []any, field string) []any {
	out := values[:0]
	for _, value := range values {
		if s, ok := value.(string); ok && s == field {
			continue
		}
		out = append(out, value)
	}
	return out
}

func CloneSchemaMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneSchemaValue(v)
	}
	return out
}

func cloneSchemaValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return CloneSchemaMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneSchemaValue(item)
		}
		return out
	case []string:
		return append([]string(nil), x...)
	case []int:
		return append([]int(nil), x...)
	case []float64:
		return append([]float64(nil), x...)
	case []bool:
		return append([]bool(nil), x...)
	}
	if v == nil {
		return nil
	}
	// Other serializable containers must not share mutable state with the
	// source. Scalars keep their Go types, including existing float64 values.
	switch reflect.ValueOf(v).Kind() {
	case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct, reflect.Pointer:
		raw, err := json.Marshal(v)
		if err != nil {
			return v
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var out any
		// Marshal produced valid JSON and decoding into a generic value cannot fail.
		_ = dec.Decode(&out)
		return out
	}
	return v
}

// MinimalExampleQuestionsArray returns a minimal valid example for ask_user error messages.
func MinimalExampleQuestionsArray() string {
	minimalExample := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which option?",
				"options": []any{
					map[string]any{"label": "Option A", "description": "First choice"},
					map[string]any{"label": "Option B", "description": "Second choice"},
				},
			},
		},
	}
	exBytes, _ := json.MarshalIndent(minimalExample, "", "  ")
	return string(exBytes)
}

// NormalizeAskUserArgs normalizes ask_user arguments by wrapping the shorthand
// form (question + options) into the canonical batch form (questions array).
// When questions is absent but question + options are present (plus optional
// why, if_unanswered, multi_select, header), wraps them into a one-element
// questions array. Preserves any non-shorthand keys (such as intent). Returns
// normalized args or an error if the shape is invalid.
func NormalizeAskUserArgs(args map[string]any) (map[string]any, error) {
	_, hasQuestions := args["questions"]
	question, hasQuestion := args["question"]
	options, hasOptions := args["options"]

	// Case 1: questions present, question/options absent → use as-is (batch form)
	if hasQuestions && !hasQuestion && !hasOptions {
		return args, nil
	}

	// Case 2: question + options present, questions absent → wrap into batch form
	if !hasQuestions && hasQuestion && hasOptions {
		// Collect optional fields
		wrapped := map[string]any{
			"question": question,
			"options":  options,
		}
		if why, ok := args["why"].(string); ok && why != "" {
			wrapped["why"] = why
		}
		if ifUnanswered, ok := args["if_unanswered"].(string); ok && ifUnanswered != "" {
			wrapped["if_unanswered"] = ifUnanswered
		}
		if multiSelect, ok := args["multi_select"].(bool); ok && multiSelect {
			wrapped["multi_select"] = multiSelect
		}
		if header, ok := args["header"].(string); ok && header != "" {
			wrapped["header"] = header
		}

		// Create normalized args with wrapped questions, preserving non-shorthand keys.
		out := make(map[string]any, len(args))
		for k, v := range args {
			if k != "question" && k != "options" && k != "why" && k != "if_unanswered" &&
				k != "multi_select" && k != "header" {
				out[k] = v
			}
		}
		out["questions"] = []any{wrapped}
		return out, nil
	}

	// Case 3: distinguish sub-cases within invalid shapes
	example := MinimalExampleQuestionsArray()

	// Sub-case 3a: both questions and question/options present
	if hasQuestions && hasQuestion {
		errorMsg := "ask_user: both 'questions' and 'question'/'options' given — supply exactly one form. Minimal example:\n" + example
		return nil, errors.New(errorMsg)
	}

	// Sub-case 3b: question present but options missing (shorthand attempted but incomplete)
	if hasQuestion && !hasOptions {
		errorMsg := "ask_user: 'options' is required when using the 'question' shorthand. Minimal example:\n" + example
		return nil, errors.New(errorMsg)
	}

	// Sub-case 3c: neither questions nor question+options present
	errorMsg := "ask_user: 'questions' is required (or use the 'question'+'options' shorthand for a single question). Minimal example:\n" + example
	return nil, errors.New(errorMsg)
}

// TruncationReason names the registry output limit that shortened a result.
type TruncationReason string

const (
	TruncatedByLines TruncationReason = "lines"
	TruncatedByChars TruncationReason = "chars"
)

// LineRange is a 1-based inclusive window of lines.
type LineRange struct {
	From, To int
}

// ExecResult holds the outcome of executing a single tool call, including
// the truncated output sent to the model, the full untruncated output, timing,
// and any image or state side-channel data.
type ExecResult struct {
	ToolName string
	CallID   string

	// Output is the truncated output sent back to the model.
	Output string

	// UncachedTurnOutput, when non-empty, holds a bounded full-output preview
	// delivered once on the immediate uncached turn before folding back to Output.
	UncachedTurnOutput string

	// EphemeralPostFold, when non-empty, holds the compact digest that replaces
	// Output in model history after the model consumes Turn k's preview.
	EphemeralPostFold string

	// FullOutput is the untruncated output (available via TOOL_CALL_END).
	FullOutput string

	// RecoverableOutput is the exact model-facing text before the registry's
	// generic output limit is applied. Unlike FullOutput, it is not replaced by
	// a TextResult's event-facing FullOutput override.
	RecoverableOutput string

	// Truncated reports whether the registry's generic output limit changed the
	// model-facing text.
	Truncated bool

	// TruncatedBy says which of the registry's limits cut the output when
	// Truncated is set: a search that hit the line cap can be raised, one that
	// hit the character cap has to be narrowed.
	TruncatedBy TruncationReason

	// OmittedLines is the 1-based inclusive line window a truncated read_file
	// result cut out, so offset/limit can fetch exactly it. Nil otherwise.
	OmittedLines *LineRange

	// Read metadata propagated from RichFileReader / PDF slicing.
	ReadStartLine      int
	ReadEndLine        int
	ReadPastEOF        bool
	ReadUnnumberedTail bool
	ReadClamped        bool
	ReadPages          string

	// UnchangedSinceTurn is set on a repeat read_file of the same path and range
	// whose file is unchanged since the read made at that turn. The content is
	// still returned; this is a hint, not a refusal.
	UnchangedSinceTurn *int

	IsError bool

	// PrevalOnly is true when this result came from execTool's pre-dispatch
	// repair step rejecting the call (kata hgm1) rather than from actually
	// running the tool - ExecuteCall below never saw this call at all.
	// Meaningless when IsError is false.
	PrevalOnly bool

	// Rejected is true when the registry refused this call BEFORE executing it.
	// Exactly these gates set it, and nothing else in this package does:
	//   - the repeated-call breaker park
	//   - an unknown tool name
	//   - ValidateRawArguments
	//   - invalid arguments JSON
	//   - the ask_user shorthand normalization (question + options)
	//   - the tool's NormalizeArgs
	//   - the tool's PreValidate
	//   - schema validation
	// It is the registry-side twin of PrevalOnly (the session repair step's
	// refusal). A tool that RAN and returned an error is NOT rejected. Claude
	// fires neither PostToolUse nor PostToolUseFailure for a refused call, so the
	// hook partition reads this flag to stay silent. Meaningless when IsError is
	// false.
	Rejected bool

	// ValidationRejected marks a registry refusal caused by invalid arguments,
	// normalization, pre-validation, or JSON Schema validation (as opposed to
	// breaker parking or unknown tool names). Always paired with Rejected=true.
	// Never serialized.
	ValidationRejected bool `json:"-"`

	// DurationMS is the wall-clock duration of the tool execution in milliseconds.
	DurationMS int64

	// ImageData and ImageMediaType carry image bytes when a tool returns
	// an ImageResult (e.g. read_file on a PNG). Providers include these
	// alongside the text output so the model can "see" the image.
	ImageData       []byte
	ImageMediaType  string
	ImagePrompt     string // from the caller: what they hope to learn
	ImageSourcePath string `json:"-"`

	// ToolState is an optional JSON-encoded snapshot emitted alongside
	// Output via the TOOL_CALL_END event. The LLM never sees this — it's a
	// side channel for dashboards and other consumers that would otherwise
	// have to reconstruct state by replaying the whole event stream.
	ToolState json.RawMessage

	// StructuredValue carries a native Go structured result side-channel for
	// programmatic consumers (such as code mode) while keeping model-facing
	// Output unchanged. Never serialized.
	StructuredValue any `json:"-"`

	// SchemaDisclosureKeys identifies complete deferred schemas delivered in Output.
	SchemaDisclosureKeys []string `json:"-"`

	// BreakerHint carries non-parking repetition or failure advice appended to
	// Output by the repeated-call breaker. Never serialized.
	BreakerHint string `json:"-"`

	// BreakerParked marks a registry refusal emitted when the repeated-call
	// breaker parked the call after reaching its failure threshold. Never serialized.
	BreakerParked bool `json:"-"`

	// CodeCallEvidence carries structured run_code provenance for durable
	// persistence on TurnToolResults. Never serialized directly on ExecResult.
	CodeCallEvidence *schema.CodeCallEvidence `json:"-"`

	// PreRetainedArtifactRef and ArtifactRetentionHandled let tools that
	// budget their own artifact retention notice inside Output (such as
	// run_code) hand their single retained artifact reference to session tool
	// completion without creating a duplicate artifact or appending a second
	// footer past the output budget. Never serialized.
	PreRetainedArtifactRef   string `json:"-"`
	ArtifactRetentionHandled bool   `json:"-"`

	// Err is the raw error the tool executor returned, preserved verbatim so a
	// caller can type-inspect it after FullOutput has already been rendered —
	// M7's escalation seam recovers the typed sandbox.DeniedError via
	// sandbox.AsDenied(res.Err). Nil on success. Never serialized (it rides only
	// in-process, between ExecuteCall and its immediate caller).
	Err error `json:"-"`

	// DeferredSchemaRecovery requests the call's schema after the batch is
	// resolved. DeferredSchemaRecoverySteer selects
	// steering delivery instead of appending to this result.
	DeferredSchemaRecovery      bool `json:"-"`
	DeferredSchemaRecoverySteer bool `json:"-"`
}

// StructuredResult is returned by tool executors that carry a native Go
// structured value alongside the model-facing text Output. dispatchedResult
// unpacks Output as the direct model text and places Value on
// ExecResult.StructuredValue without altering direct-call Output.
type StructuredResult struct {
	Output string
	Value  any
}

// GrepMatch represents one structured grep entry across content,
// files_with_matches, and count output modes.
type GrepMatch = execenv.StructuredGrepRow

// ErrCompleteOutputExceedsLimit is the typed failure a StateResult with
// RequireCompleteOutput produces when the configured output policy would
// truncate its content: the operation promised complete content, so a partial
// result is an error, never a successful truncation.
var ErrCompleteOutputExceedsLimit = errors.New("complete output exceeds configured limit")

// StateResult is returned by tool executors that want to emit a
// structured state snapshot alongside the terse string reply. Output is
// what goes to the LLM; State is JSON-marshaled into TOOL_CALL_END's
// tool_state field.
type StateResult struct {
	Output string
	// UncachedTurnOutput optionally carries a larger bounded preview for Turn k
	// while Output retains the compact post-fold digest checked against registry
	// limits.
	UncachedTurnOutput string
	State              any
	// IsError marks the result as a failed execution even though Output is the
	// model-facing text: a structured failure (for example a shell that could
	// not start) is still a failure, and consumers such as the goal
	// no-progress signal and the failure breaker must treat it as one.
	IsError bool
	// RequireCompleteOutput opts this result into complete-or-fail shaping:
	// when the registry's output policy would truncate Output, the dispatch
	// fails with ErrCompleteOutputExceedsLimit instead of returning partial
	// content. Only operations that promise complete content set it.
	RequireCompleteOutput bool
	// StructuredValue carries a native Go structured result side-channel for
	// programmatic consumers (such as code mode) while keeping model-facing
	// Output unchanged. Never serialized.
	StructuredValue any `json:"-"`

	// SchemaDisclosures locates trusted items in a single-line JSON object Output.
	SchemaDisclosures []SchemaDisclosureSpan `json:"-"`
}

// SchemaDisclosureSpan identifies a complete tool schema at its source position.
type SchemaDisclosureSpan struct {
	Key        string
	Start, End int // half-open byte range in Output
}

// TextResult is returned by executors that need different text for the model
// and for the full TOOL_CALL_END event payload.
type TextResult struct {
	Output             string
	FullOutput         string
	ReadStartLine      int
	ReadEndLine        int
	ReadPastEOF        bool
	ReadUnnumberedTail bool
	ReadClamped        bool
	StructuredValue    any
}

// ImageResult is returned by tool executors (e.g. read_file) when a file is
// an image. Text is the human-readable description sent as the tool output;
// Data and MediaType carry the raw image for multimodal models.
type ImageResult struct {
	Text       string
	Data       []byte
	MediaType  string
	Prompt     string // what the caller hopes to learn from this image
	ReadPages  string
	SourcePath string
}

// ParseImageResult checks if ReadFile output is an image response (the [image: ...]
// format produced by execenv.LocalExecutionEnvironment) and extracts the raw bytes.
// Returns nil if the output is not an image.
func ParseImageResult(path, readFileOutput string) *ImageResult {
	if !strings.HasPrefix(readFileOutput, "[image:") {
		return nil
	}
	text, rest, found := strings.Cut(readFileOutput, "\n")
	if !found {
		return nil
	}
	b64 := strings.TrimSpace(rest)
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil
	}
	mt := llm.InferMimeTypeFromPath(path)
	if mt == "" {
		mt = "image/png"
	}
	return &ImageResult{
		Text:       text,
		Data:       data,
		MediaType:  mt,
		SourcePath: path,
	}
}

// ParseDocumentResult checks if ReadFile output is a document response (the [document: ...]
// format produced by execenv.LocalExecutionEnvironment for PDFs). Returns an ImageResult so the
// same vision side-channel pipeline handles both images and documents.
func ParseDocumentResult(path string, readFileOutput string) *ImageResult {
	if !strings.HasPrefix(readFileOutput, "[document:") {
		return nil
	}
	text, rest, found := strings.Cut(readFileOutput, "\n")
	if !found {
		return nil
	}
	b64 := strings.TrimSpace(rest)
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil
	}
	return &ImageResult{
		Text:       text,
		Data:       data,
		MediaType:  "application/pdf",
		SourcePath: path,
	}
}

// RegisteredTool is a registered tool: the embedded llm.Tool (definition and
// Execute), its compiled validation schema, output limit, and the agent-layer
// executor that receives the execenv.ExecutionEnvironment.
type RegisteredTool struct {
	llm.Tool   // embeds Definition + Execute
	Schema     *jsonschema.Schema
	Limit      schema.ToolOutputLimit
	OmitIntent bool
	// CommunicateOutputBound disables default-envelope repairs on the result
	// tool when its output schema or allowed decisions were explicitly bound.
	CommunicateOutputBound bool
	// UnmarshalArgs optionally preserves tool-specific values before preparation
	// and dispatch validate them. Nil retains encoding/json's float64 numbers.
	UnmarshalArgs func([]byte, *map[string]any) error
	// NormalizeArgs optionally canonicalizes arguments immediately before schema
	// validation. It must preserve all non-normalized caller values. The failure
	// breaker's fingerprint runs it too, on a copy whose numbers are int64,
	// float64, or json.Number (an integer past int64), so it must not mutate its
	// input or depend on a number's Go type.
	NormalizeArgs func(map[string]any) (map[string]any, error)
	// PreValidate optionally rejects a tool-specific argument shape before the
	// generic JSON schema validator renders its diagnostic.
	PreValidate func(args map[string]any) error
	// Agent-layer executor with environment context.
	Exec func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error)
}

// UnmarshalArguments is the shared argument decoder for preparation and dispatch.
func (t RegisteredTool) UnmarshalArguments(raw []byte, args *map[string]any) error {
	if t.UnmarshalArgs != nil {
		return t.UnmarshalArgs(raw, args)
	}
	return json.Unmarshal(raw, args)
}

// Registry is a concurrency-safe collection of registered tools.
type Registry struct {
	mu                sync.RWMutex
	tools             map[string]RegisteredTool
	resultToolName    string
	resultToolNameSet bool

	// breaker is this dispatch scope's record of repeated identical calls.
	// One registry per session, so the ledger is per-session; it carries its
	// own mutex and is never guarded by r.mu.
	breaker *failureLedger

	// argumentParseObserver is a test observation seam: when non-nil it runs
	// once per argument-body parse, so a test can prove dispatch parses a
	// call's arguments once. Nil in production.
	argumentParseObserver func()
}

// parseArguments decodes one argument body through the observation seam.
func (r *Registry) parseArguments(raw []byte) parsedArguments {
	parsed := parseArguments(raw)
	if r.argumentParseObserver != nil {
		r.argumentParseObserver()
	}
	return parsed
}

// NewRegistry returns an empty Registry ready for tool registration.
func NewRegistry() *Registry {
	return &Registry{tools: map[string]RegisteredTool{}, breaker: newFailureLedger()}
}

// Clone returns an independent registry with the same registered tools.
// Compiled schemas are immutable after registration, so clones share schema
// pointers while keeping their tool maps isolated. A clone is a new dispatch
// scope, so it starts with the fresh breaker ledger NewRegistry gives it —
// repeated-call state must never leak out of the session that produced it.
func (r *Registry) Clone() *Registry {
	out := NewRegistry()
	if r == nil {
		return out
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.tools) > 0 {
		out.tools = make(map[string]RegisteredTool, len(r.tools))
		for name, registered := range r.tools {
			registered.Definition.Parameters = CloneSchemaMap(registered.Definition.Parameters)
			if strict := registered.Definition.Strict; strict != nil {
				strictCopy := *strict
				registered.Definition.Strict = &strictCopy
			}
			out.tools[name] = registered
		}
	}
	out.resultToolName = r.resultToolName
	out.resultToolName = r.resultToolName
	out.resultToolNameSet = r.resultToolNameSet
	return out
}

// SetResultToolName records the session's configured result tool name so
// breaker nudges name the actual result tool. Passing "" marks the session as
// having no result tool (such as a ToolsOnly ACP host) so nudges instruct the
// model to end its turn without calling a tool rather than falling back to
// communicate.
func (r *Registry) SetResultToolName(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.resultToolName = strings.TrimSpace(name)
	r.resultToolNameSet = true
	r.mu.Unlock()
}

func (r *Registry) resultToolForNudge() (string, bool) {
	if r == nil {
		return DefaultResultToolName, false
	}
	r.mu.RLock()
	name, set := r.resultToolName, r.resultToolNameSet
	r.mu.RUnlock()
	if set && name == "" {
		return "", true
	}
	if name == "" {
		return DefaultResultToolName, false
	}
	return name, false
}

// Register validates and stores a tool in the registry. It rejects an invalid
// tool name or a missing executor, injects the intent parameter into work-tool
// definitions, applies a default output limit when none is set, compiles (or
// reuses) the argument schema, and bridges llm.Tool.Execute from Exec when unset.
func (r *Registry) Register(t RegisteredTool) error {
	if err := llm.ValidateToolName(t.Definition.Name); err != nil {
		return err
	}
	if t.OmitIntent {
		t.Definition = WithoutIntentParameter(t.Definition)
	} else {
		t.Definition = WithIntentParameter(t.Definition)
	}
	if strings.TrimSpace(t.Definition.Description) == "" {
		slog.Warn("tool registered with empty description", "tool", t.Definition.Name)
	}
	if t.Exec == nil {
		return fmt.Errorf("tool %s missing executor", t.Definition.Name)
	}
	if t.Limit.MaxChars == 0 {
		t.Limit = defaultToolLimit(t.Definition.Name)
	}
	if t.Schema == nil {
		// compileSchema memoizes by parameters, so a re-registration with
		// unchanged parameters gets the schema already compiled for them and
		// one that changes them (a delegate's communicate gains a result_schema)
		// compiles its own.
		s, err := compileSchema(t.Definition.Parameters)
		if err != nil {
			return fmt.Errorf("tool %s schema: %w", t.Definition.Name, err)
		}
		t.Schema = s
	}
	// Bridge llm.Tool.Execute from Exec if not already set.
	if t.Execute == nil && t.Exec != nil {
		exec := t.Exec // capture for closure
		t.Execute = func(ctx context.Context, args any) (any, error) {
			parsed, ok := args.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("expected map[string]any, got %T", args)
			}
			return exec(ctx, nil, parsed) // nil env for standalone usage
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = map[string]RegisteredTool{}
	}
	r.tools[t.Definition.Name] = t
	return nil
}

// Definitions returns the tool definitions for all registered tools, sorted by
// name so the registry's contribution to the advertised tool list is stable
// across sessions built from the same configuration.
func (r *Registry) Definitions() []llm.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]llm.ToolDefinition, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t.Definition)
	}
	slices.SortFunc(out, func(a, b llm.ToolDefinition) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// Restrict removes all tools except those in the allowed set.
// The result tool (communicate or its configured alias) is always kept
// (subagents need it to return results). The resultToolName parameter
// specifies the name to preserve; pass empty string for "communicate".
func (r *Registry) Restrict(allowed map[string]bool, resultToolName string) {
	if resultToolName == "" {
		resultToolName = DefaultResultToolName
	}
	allowed[resultToolName] = true
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.tools {
		if !allowed[name] {
			delete(r.tools, name)
		}
	}
}

// Remove deletes a single tool from the registry.
func (r *Registry) Remove(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
}

// RegisteredNames returns a set of all currently registered tool names.
func (r *Registry) RegisteredNames() map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make(map[string]bool, len(r.tools))
	for name := range r.tools {
		names[name] = true
	}
	return names
}

// RequiresOutputRecovery reports whether names includes a registered tool whose
// generic registry limit can omit model-facing text. Unknown names and the
// recovery reader itself do not create a recovery requirement.
func (r *Registry) RequiresOutputRecovery(names []string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, name := range names {
		registered, ok := r.tools[name]
		if !ok || name == "read_transcript" {
			continue
		}
		lim := registered.Limit
		if lim.MaxChars > 0 || lim.MaxLines > 0 {
			return true
		}
	}
	return false
}

// Get returns the named registered tool, or nil if it is not registered.
func (r *Registry) Get(name string) *RegisteredTool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	if !ok {
		return nil
	}
	return &t
}

// OverrideLimits applies per-tool output-limit overrides to already-registered
// tools. For each named tool present in the registry, the non-zero fields of
// the override replace the corresponding fields of that tool's current limit;
// unknown tool names are ignored. A nil or empty map is a no-op.
func (r *Registry) OverrideLimits(overrides map[string]schema.ToolOutputLimit) {
	if len(overrides) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, lim := range overrides {
		t, ok := r.tools[name]
		if !ok {
			continue
		}
		if lim.MaxChars > 0 {
			t.Limit.MaxChars = lim.MaxChars
		}
		if lim.MaxLines > 0 {
			t.Limit.MaxLines = lim.MaxLines
		}
		if lim.Strategy != "" {
			t.Limit.Strategy = lim.Strategy
		}
		r.tools[name] = t
	}
}

// Names returns the names of all registered tools, sorted alphabetically.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.tools))
	for name := range r.tools {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// ExecuteCall runs a single tool call: it looks up the tool, parses and
// schema-validates the arguments, invokes the executor, and returns a
// truncated ExecResult. Unknown tools, invalid arguments, failed validation,
// and executor errors are each returned as an error result. ImageResult and
// StateResult values are unpacked into the result's image and state fields.
func (r *Registry) ExecuteCall(ctx context.Context, env execenv.ExecutionEnvironment, call llm.ToolCallData) ExecResult {
	return r.executeCall(ctx, env, call, false)
}

// ExecutePreparedCall runs a session-prepared call. Preparation has already
// normalized and prevalidated arguments, so it preserves ExecuteCall's generic
// execution behavior without applying a RegisteredTool.PreValidate twice.
func (r *Registry) ExecutePreparedCall(ctx context.Context, env execenv.ExecutionEnvironment, call llm.ToolCallData) ExecResult {
	return r.executeCall(ctx, env, call, true)
}

func (r *Registry) executeCall(ctx context.Context, env execenv.ExecutionEnvironment, call llm.ToolCallData, prevalidated bool) ExecResult {
	name := call.Name
	callID := call.ID
	if strings.TrimSpace(callID) == "" {
		callID = SynthesizedCallID()
	}

	// A signature that has already failed the same way twice is refused here,
	// after the tool is resolved (its NormalizeArgs feeds the key) and the key
	// is computed, but before any validation or execution. The refusal is
	// deliberately not recorded:
	// recording the refusal's own body would replace the stored hash and
	// release the next identical call. Only failures park — a repeated
	// identical *success* may still be the call that finally sees the world
	// change, and refusing it would strand a session repeating its result tool.
	// A read-only call is never parked either: the file, job, session, or
	// memory page it reads may have appeared since the last failure, so its
	// repeat must re-check the world (it still gets the failure nudge).
	// model_list is an exact JSON continuation protocol. Repeating a page is a
	// valid retry, and appending breaker text would corrupt its bounded envelope.
	judged := !breakerBypassed(ctx) && name != "model_list"
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	// Compute both ledger keys once for this dispatch. check, clearFailures,
	// and record all consult the same two keys, so the argument body is
	// canonicalized at most once per call instead of once per ledger operation.
	// The fingerprint applies the tool's NormalizeArgs, the same rule dispatch
	// applies below; an unknown tool's zero RegisteredTool has none, so it is
	// still judged on its raw arguments.
	replayed := []byte(call.WireArguments())
	// Parse the body once: the semantic ledger key and the handler's argument
	// map both read this decode, rather than paying a second parse per call.
	parsed := r.parseArguments(replayed)
	key := newDispatchKey(name, replayed, parsed, t.NormalizeArgs)
	if judged {
		if !t.ReadOnly {
			if failStreak, _, snippets := r.breaker.check(key); failStreak >= breakerThreshold {
				res := rejectedResult(name, callID, failureParkText(name, snippets), defaultToolLimit(name))
				res.BreakerParked = true
				return res
			}
		}
	} else {
		// A human authorized this dispatch, which retires the refusals that
		// led here as evidence. Clearing rather than merely skipping judgement
		// is what keeps a repeatedly-approved call approvable: the grant is
		// per-invocation, so the same call comes back and is denied again, and
		// a streak that only ever grows would park the next one before
		// dispatch — with no typed error left to raise another approval card.
		r.breaker.clearFailures(key)
	}

	if !ok {
		msg := "unknown tool: " + name
		return rejectedResult(name, callID, msg, defaultToolLimit(name))
	}

	if err := ValidateRawArguments(replayed); err != nil {
		return validationRejectedResult(name, callID, err.Error(), defaultToolLimit(name))
	}

	var args map[string]any
	if t.UnmarshalArgs == nil {
		if decoded, ok := dispatchArguments(parsed); ok {
			args = decoded
		}
	}
	if args == nil && len(call.Arguments) > 0 {
		if err := t.UnmarshalArguments(call.Arguments, &args); err != nil {
			msg := fmt.Sprintf("invalid tool arguments JSON: %v", err)
			return validationRejectedResult(name, callID, msg, t.Limit)
		}
	}
	if args == nil {
		args = map[string]any{}
	}

	// Normalize ask_user shorthand form (question + options) into batch form (questions array)
	// before schema validation, so both forms are validated against the same schema.
	if name == "ask_user" {
		normalized, err := NormalizeAskUserArgs(args)
		if err != nil {
			return validationRejectedResult(name, callID, err.Error(), t.Limit)
		}
		args = normalized
	}
	if t.NormalizeArgs != nil {
		normalized, err := t.NormalizeArgs(args)
		if err != nil {
			return validationRejectedResult(name, callID, err.Error(), t.Limit)
		}
		args = normalized
	}

	if !prevalidated && t.PreValidate != nil {
		if err := t.PreValidate(args); err != nil {
			return validationRejectedResult(name, callID, err.Error(), t.Limit)
		}
	}

	if err := t.Schema.Validate(args); err != nil {
		msg := fmt.Sprintf("tool args schema validation failed: %v", err)
		return validationRejectedResult(name, callID, msg, t.Limit)
	}

	intent, _ := args["intent"].(string)
	delete(args, "intent")
	// The handler can no longer see intent in args — but the shell tool
	// stamps it onto the job record (so job surfaces can show why the
	// model said it is running the command), so keep it reachable on ctx.
	// Set unconditionally: a nested call reusing a context that already
	// carries a stale intent would otherwise inherit it when this call
	// omits intent.
	ctx = context.WithValue(ctx, ctxIntentKey{}, strings.TrimSpace(intent))
	v, err := t.Exec(ctx, env, args)
	res := dispatchedResult(name, callID, dispatchLimit(name, t.Limit, args), v, err)
	if judged {
		if !res.IsError && schema.IsQuietCommunicateState(res.ToolState) {
			// Successful quiet yields legitimately repeat across consecutive
			// notification or watch wakes while background work completes;
			// clear any prior failure run without counting body repetition.
			r.breaker.clearFailures(key)
			return res
		}
		// Recorded on the untruncated body, before any nudge is appended, so
		// the nudge cannot poison the body hash. FullOutput rather than
		// Output: a TruncTail tool renders every over-limit error behind the
		// same truncation banner, and classing on that banner would read two
		// unrelated failures as one and park a call that never repeated
		// itself. Nudging after truncation is deliberate: the text must
		// survive the limiter.
		judgedBody := res.FullOutput
		if judgedBody == "" {
			judgedBody = res.Output
		}
		failStreak, repeatStreak := r.breaker.record(key, res.IsError, judgedBody)
		switch {
		case failStreak >= breakerThreshold:
			appendIntervention(&res, failureNudgeText)
		case repeatStreak >= breakerThreshold:
			// Repeats on every subsequent identical result: nothing else
			// applies pressure once repetition is never parked.
			resultTool, noResultTool := r.resultToolForNudge()
			appendIntervention(&res, repetitionNudgeTextForMode(repeatStreak, resultTool, noResultTool))
		}
	}
	return res
}

// dispatchedResult turns an executor's return into an ExecResult, unpacking
// the side-channel result shapes. It is the single point every dispatched
// call funnels through, so the breaker sees every executed result exactly once.
func dispatchedResult(name, callID string, lim schema.ToolOutputLimit, v any, err error) ExecResult {
	if sr, ok := v.(StructuredResult); ok {
		full := sr.Output
		isErr := err != nil
		if err != nil && strings.TrimSpace(full) == "" {
			full = fmt.Sprintf("%v", err)
		}
		res := truncateResult(name, callID, full, isErr, lim)
		res.Err = err
		res.StructuredValue = sr.Value
		return res
	}
	if err != nil {
		full := ""
		if v != nil {
			full = toolValueToString(v)
		}
		if strings.TrimSpace(full) == "" {
			full = fmt.Sprintf("%v", err)
		}
		res := truncateResult(name, callID, full, true, lim)
		res.Err = err // preserved verbatim for typed inspection (sandbox.AsDenied)
		return res
	}

	// ImageResult carries both text and raw image bytes.
	if img, ok := v.(ImageResult); ok {
		mediaType := strings.ToLower(strings.TrimSpace(img.MediaType))
		if mediaType != "application/pdf" {
			decodedMediaType, err := llm.RasterMediaType(img.Data)
			if err != nil {
				return truncateResult(name, callID, fmt.Sprintf("invalid image data: %v", err), true, lim)
			}
			img.MediaType = decodedMediaType
		}
		res := truncateResult(name, callID, img.Text, false, lim)
		res.ImageData = img.Data
		res.ImageMediaType = img.MediaType
		res.ImagePrompt = img.Prompt
		res.ImageSourcePath = img.SourcePath
		res.ReadPages = img.ReadPages
		return res
	}

	if er, ok := v.(ExecResult); ok {
		if er.ToolName == "" {
			er.ToolName = name
		}
		if er.CallID == "" {
			er.CallID = callID
		}
		if er.FullOutput == "" {
			er.FullOutput = er.Output
		}
		return er
	}

	// StateResult carries an LLM-facing Output plus a JSON-serializable
	// State snapshot that rides along on the TOOL_CALL_END event.
	if st, ok := v.(StateResult); ok {
		res := truncateResult(name, callID, st.Output, st.IsError, lim)
		if st.RequireCompleteOutput && res.Truncated {
			// The operation promised complete content: a configured limit
			// produces an explicit complete-delivery failure, never a
			// successful partial result.
			res.IsError = true
			res.Err = ErrCompleteOutputExceedsLimit
			res.Output = res.Err.Error()
			res.FullOutput = ""
			res.RecoverableOutput = ""
			res.Truncated = false
		} else {
			res.StructuredValue = st.StructuredValue
		}
		if !res.IsError && len(st.SchemaDisclosures) > 0 {
			res.SchemaDisclosureKeys = retainedJSONSchemaKeys(st.Output, res.Output, st.SchemaDisclosures)
		}
		if st.State != nil {
			if data, err := json.Marshal(st.State); err == nil {
				res.ToolState = data
			} else {
				slog.Warn("tool StateResult.State marshal failed", "tool", name, "err", err)
			}
		}
		if !res.IsError && st.UncachedTurnOutput != "" {
			res.UncachedTurnOutput = st.UncachedTurnOutput
		}
		return res
	}

	if text, ok := v.(TextResult); ok {
		res := truncateResult(name, callID, text.Output, false, lim)
		if text.FullOutput != "" {
			res.FullOutput = text.FullOutput
		}
		res.ReadStartLine = text.ReadStartLine
		res.ReadEndLine = text.ReadEndLine
		res.ReadPastEOF = text.ReadPastEOF
		res.ReadUnnumberedTail = text.ReadUnnumberedTail
		res.ReadClamped = text.ReadClamped
		res.StructuredValue = text.StructuredValue
		return res
	}

	full := toolValueToString(v)
	return truncateResult(name, callID, full, false, lim)
}

// Clipping one-line JSON leaves its prefix on line one and its suffix (if
// any) after the cut marker. Other lines are registry prose, not JSON bytes.
// Count only items whose original byte range is wholly on one retained side.
func retainedJSONSchemaKeys(full, output string, spans []SchemaDisclosureSpan) []string {
	head, rest, _ := strings.Cut(output, "\n")
	headEnd, tailStart := 0, len(full)
	if strings.HasPrefix(full, head) {
		headEnd = len(head)
	}
	for line := range strings.SplitSeq(rest, "\n") {
		if strings.HasSuffix(full, line) {
			tailStart = min(tailStart, len(full)-len(line))
		}
	}
	var keys []string
	for _, span := range spans {
		if span.End <= headEnd || span.Start >= tailStart {
			keys = append(keys, span.Key)
		}
	}
	return keys
}

// legacyTruncationMarker is the wording the registry used before the current
// markers; archived transcripts still carry it.
const legacyTruncationMarker = "[WARNING: Tool output was truncated."

// truncationMarkers are the substrings a truncated result's text carries.
// truncateResult appends the footer to every truncated result, and the
// per-strategy helpers add their own count notice; both are listed because
// archived sessions predate the footer. A consumer that recognizes truncated
// tool output by text (doctor's transcript health) calls IsTruncatedOutput, so
// new wording belongs in this one list.
var truncationMarkers = []string{
	"[Tool output was truncated.]",
	"[Output truncated: ",
	"total lines; showing first ",
	"lines omitted ...]",
	legacyTruncationMarker,
}

// IsTruncatedOutput reports whether recorded tool-result text carries a
// truncation marker this registry emits, or the legacy wording archived
// sessions carry. It exists so a reader of recorded results (doctor's
// transcript health) counts truncations by the registry's own definition
// instead of a second copy of these strings.
func IsTruncatedOutput(text string) bool {
	return slices.ContainsFunc(truncationMarkers, func(marker string) bool {
		return strings.Contains(text, marker)
	})
}

// ApplyOutputLimit applies lim's character limit, line limit, and truncation
// strategy to text, returning the truncated text and the primary reason any
// content was removed (empty when text fit within lim).
func ApplyOutputLimit(text string, lim schema.ToolOutputLimit) (string, TruncationReason) {
	if lim.Strategy == schema.TruncHeadCount {
		return truncateHeadCountReason(text, lim.MaxLines, lim.MaxChars)
	}
	out := text
	var reason TruncationReason
	if cut, charTruncated := truncateChars(out, lim.MaxChars, lim.Strategy); charTruncated {
		out = cut
		reason = TruncatedByChars
	}
	if lim.MaxLines > 0 {
		if cut, lineTruncated := truncateLines(out, lim.MaxLines); lineTruncated {
			out = cut
			if reason == "" {
				reason = TruncatedByLines
			}
		}
	}
	return out, reason
}

func truncateResult(toolName, callID, full string, isErr bool, lim schema.ToolOutputLimit) ExecResult {
	out, reason := ApplyOutputLimit(full, lim)
	truncated := reason != ""
	var omitted *LineRange
	if truncated && out != full {
		out += "\n[Tool output was truncated.]"
		if (toolName == "read_file" || toolName == "memory_read") && reason == TruncatedByChars && lim.Strategy == schema.TruncHeadTail {
			omitted = omittedNumberedLines(full, lim.MaxChars)
			if omitted != nil {
				out += fmt.Sprintf("\n[Lines %d-%d were cut; %s with offset=%d limit=%d returns them.]", omitted.From, omitted.To, toolName, omitted.From, omitted.To-omitted.From+1)
			}
		}
		if toolName == "grep" && reason == TruncatedByChars {
			out += "\n[The size cap cut this search; raising max_results will not return more. Narrow the path or glob_filter.]"
		}
		if toolName == "grep" && !isErr && grepTimeoutNoteClipped(full, out) {
			out += "\n" + searchresult.GrepTimeoutNote
		}
	}
	return ExecResult{
		ToolName:          toolName,
		CallID:            callID,
		Output:            out,
		FullOutput:        full,
		RecoverableOutput: full,
		Truncated:         truncated,
		TruncatedBy:       reason,
		OmittedLines:      omitted,
		IsError:           isErr,
	}
}

// grepTimeoutNoteClipped reports whether full's trailing note is the grep
// timeout warning and clipping dropped that exact line. Only notes are
// inspected, never match text.
func grepTimeoutNoteClipped(full, clipped string) bool {
	if !HasTrailingGrepTimeoutNote(full) {
		return false
	}
	_, clippedNotes := searchresult.Split(clipped)
	return !slices.Contains(strings.Split(clippedNotes, "\n"), searchresult.GrepTimeoutNote)
}

// HasTrailingGrepTimeoutNote reports whether the notes block of a formatted
// grep result ends with the exact timeout warning line. Intermediate note
// lines (including raw tail records) cannot trigger it.
func HasTrailingGrepTimeoutNote(text string) bool {
	_, notes := searchresult.Split(text)
	last := notes
	if i := strings.LastIndexByte(last, '\n'); i >= 0 {
		last = last[i+1:]
	}
	return last == searchresult.GrepTimeoutNote
}

// rejectedResult is truncateResult for a call a pre-execution gate refused.
// Every refusal return in executeCall goes through this, so Rejected is set at
// exactly the gates its doc names and a result built for a dispatched tool
// (dispatchedResult) can never carry it.
func rejectedResult(toolName, callID, full string, lim schema.ToolOutputLimit) ExecResult {
	res := truncateResult(toolName, callID, full, true, lim)
	res.Rejected = true
	return res
}

func validationRejectedResult(toolName, callID, full string, lim schema.ToolOutputLimit) ExecResult {
	res := rejectedResult(toolName, callID, full, lim)
	res.ValidationRejected = true
	return res
}

// omittedNumberedLines is the window of line-numbered text that
// truncateChars's head/tail cut at limit drops. Both boundary lines
// are included because each is shown only in part. It returns nil when the
// text at either boundary carries no line number.
func omittedNumberedLines(full string, limit int) *LineRange {
	runes := []rune(full)
	headCount := limit / 2
	tailStart := len(runes) - (limit - headCount)
	if headCount <= 0 || tailStart <= headCount {
		return nil
	}
	from, ok := numberedLineAt(runes, headCount)
	if !ok {
		return nil
	}
	to, ok := numberedLineAt(runes, tailStart)
	if !ok {
		return nil
	}
	return &LineRange{From: from, To: to}
}

// numberedLineAt parses the "%d\t" or "%d:" prefix of the line containing runes[pos].
func numberedLineAt(runes []rune, pos int) (int, bool) {
	start := pos
	for start > 0 && runes[start-1] != '\n' {
		start--
	}
	end := start
	for end < len(runes) && runes[end] != '\t' && runes[end] != ':' && runes[end] != '\n' {
		end++
	}
	if end >= len(runes) || (runes[end] != '\t' && runes[end] != ':') {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(runes[start:end])))
	return n, err == nil
}

func truncateChars(s string, limit int, strategy schema.TruncationStrategy) (string, bool) {
	runes := []rune(s)
	if limit <= 0 || len(runes) <= limit {
		return s, false
	}
	removed := len(runes) - limit
	switch strategy {
	case schema.TruncHead:
		return truncateHeadChars(s, limit, false)
	case schema.TruncTail:
		// Spec: keep the last max_chars characters and prepend a warning.
		marker := fmt.Sprintf("[Output truncated: %d characters removed from the beginning.]\n\n", removed)
		return marker + string(runes[len(runes)-limit:]), true
	default:
		// Spec: head/tail split plus an explicit warning about omitted middle.
		headCount := limit / 2
		tailCount := limit - headCount
		marker := fmt.Sprintf("\n\n[Output truncated: %d characters removed from the middle.]\n\n", removed)
		return string(runes[:headCount]) + marker + string(runes[len(runes)-tailCount:]), true
	}
}

// truncateHeadCountReason bounds glob/grep-shaped output (one match per line, though
// grep's context_lines can add several output lines per match plus "--" group
// separators, so this counts LINES, not matches) by keeping the first
// maxEntries lines and appending a count-only structural summary. Unlike truncateChars'
// TruncTail case, this never drops the head of the result: an agent scanning
// an unscoped search always sees the earliest (and, per Glob/Grep's own
// ordering, most relevant) matches, with an explicit count of what was
// omitted rather than a silently smaller result.
//
// After the line-count bound is applied, maxChars (when positive) further
// bounds the result's character count by truncating from the TAIL and
// appending a warning. The earliest entries survive; trailing notes, including
// the line-count summary, are dropped whole when the character bound fires.
// A single enormous matched line still cannot balloon past both bounds.
//
// It names the limit that cut the output. The character cap is reported when
// both fire: it is the one a larger entry cap cannot lift.
func truncateHeadCountReason(s string, maxEntries, maxChars int) (string, TruncationReason) {
	if maxEntries <= 0 || s == "" {
		return s, ""
	}
	out := s
	var reason TruncationReason
	lines := strings.Split(s, "\n")
	total := len(lines)
	if total > maxEntries {
		shown := lines[:maxEntries]
		// Like the search tools' own notes, the summary follows a blank
		// line (searchresult.WithNotes), so no reader counts it as a hit.
		summary := fmt.Sprintf("\n\n[%d total lines; showing first %d; %d lines omitted]", total, maxEntries, total-maxEntries)
		out = strings.Join(shown, "\n") + summary
		reason = TruncatedByLines
	}
	if maxChars > 0 {
		var charTruncated bool
		out, charTruncated = truncateCharsFromTailWithStatus(out, maxChars)
		if charTruncated {
			reason = TruncatedByChars
		}
	}
	return out, reason
}

// truncateCharsFromTailWithStatus keeps an entry prefix and a complete warning
// marker when s exceeds limit. Existing notes after the first blank line are
// dropped whole, never cut into fragments. The removed count includes them.
func truncateCharsFromTailWithStatus(s string, limit int) (string, bool) {
	return truncateHeadChars(s, limit, true)
}

func truncateHeadChars(s string, limit int, splitNotes bool) (string, bool) {
	runes := []rune(s)
	if limit <= 0 || len(runes) <= limit {
		return s, false
	}
	entryRunes := len(runes)
	if splitNotes {
		entries, _ := searchresult.Split(s)
		if len(entries) != len(s) {
			entryRunes = utf8.RuneCountInString(entries)
		}
	}
	removed := len(runes) - limit
	for {
		marker := fmt.Sprintf("\n\n[Output truncated: %d characters removed from the end.]", removed)
		keep := min(max(limit-len([]rune(marker)), 0), entryRunes)
		actualRemoved := len(runes) - keep
		if actualRemoved == removed {
			return string(runes[:keep]) + marker, true
		}
		removed = actualRemoved
	}
}

func truncateLines(s string, limit int) (string, bool) {
	if limit <= 0 {
		return s, false
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= limit {
		return s, false
	}
	headCount := limit / 2
	tailCount := limit - headCount
	omitted := len(lines) - headCount - tailCount
	marker := fmt.Sprintf("\n[... %d lines omitted ...]\n", omitted)
	head := strings.Join(lines[:headCount], "\n")
	tail := strings.Join(lines[len(lines)-tailCount:], "\n")
	return head + marker + tail, true
}

// grepNoteLines is the room past max_results that a grep result's blank line
// and up to three trailing producer notes need.
const grepNoteLines = 4

// dispatchLimit is the output limit for one call. grep's max_results counts
// output lines, so a caller who raises it past the registry's line cap must not
// be cut back to that cap; the character cap still bounds the result.
func dispatchLimit(name string, lim schema.ToolOutputLimit, args map[string]any) schema.ToolOutputLimit {
	if name != "grep" || lim.Strategy != schema.TruncHeadCount {
		return lim
	}
	if v, ok := args["max_results"].(float64); ok {
		// The clamp keeps an absurd value from overflowing the conversion.
		lim.MaxLines = max(lim.MaxLines, int(min(v, 1<<30))+grepNoteLines)
	}
	return lim
}

func defaultToolLimit(toolName string) schema.ToolOutputLimit {
	switch toolName {
	case "read_file", "memory_read":
		return schema.ToolOutputLimit{MaxChars: 50_000, Strategy: schema.TruncHead}
	case "shell":
		return schema.ToolOutputLimit{MaxChars: 6_000, MaxLines: 120, Strategy: schema.TruncHeadTail}
	case "grep", "memory_search":
		return schema.ToolOutputLimit{MaxChars: 20_000, MaxLines: 200, Strategy: schema.TruncHeadCount}
	case "glob":
		return schema.ToolOutputLimit{MaxChars: 20_000, MaxLines: 500, Strategy: schema.TruncHeadCount}
	case "edit_file", "memory_edit":
		return schema.ToolOutputLimit{MaxChars: 10_000, Strategy: schema.TruncTail}
	case "apply_patch":
		return schema.ToolOutputLimit{MaxChars: 10_000, Strategy: schema.TruncTail}
	case "write_file", "memory_write", "memory_delete":
		return schema.ToolOutputLimit{MaxChars: 1_000, Strategy: schema.TruncTail}
	case "delegate":
		return schema.ToolOutputLimit{MaxChars: 20_000, Strategy: schema.TruncHeadTail}
	case "task_list":
		return schema.ToolOutputLimit{MaxChars: 20_000, Strategy: schema.TruncTail}
	case "web_fetch":
		return schema.ToolOutputLimit{MaxChars: 20_000, Strategy: schema.TruncHeadTail}
	case "communicate":
		return schema.ToolOutputLimit{MaxChars: 5_000, Strategy: schema.TruncTail}
	case "use_skill":
		// Skill content is complete-or-fail (StateResult.RequireCompleteOutput):
		// no default suffix truncation. Explicit configured limits still apply
		// and produce a complete-delivery failure rather than a partial body.
		return schema.ToolOutputLimit{}
	default:
		return schema.ToolOutputLimit{MaxChars: 20_000, Strategy: schema.TruncHeadTail}
	}
}

// compiledSchemaCache memoizes compiled schemas across registries. Tool
// parameter schemas are static (built-in tools are fixed; MCP/plugin tools are
// fixed per server), so compilation — ~2.4ms of every session's registry build —
// is pure repeated work. The compiled *jsonschema.Schema is read-only and safe
// for concurrent validation, so it is shared. Keyed by the marshaled params, so
// distinct schemas never collide; bounded by the number of distinct schemas.
var (
	compiledSchemaMu    sync.Mutex
	compiledSchemaCache = map[string]*jsonschema.Schema{}
)

func compileSchema(params map[string]any) (schema *jsonschema.Schema, err error) {
	return compileSchemaWith(params, nil, nil)
}

func compileSchemaWith(params map[string]any, addResource func(*jsonschema.Compiler, string, io.Reader) error, compile func(*jsonschema.Compiler, string) (*jsonschema.Schema, error)) (schema *jsonschema.Schema, err error) {
	// The jsonschema library has multiple panic() sites for malformed inputs.
	// Recover so a bad MCP/plugin tool schema doesn't crash the process.
	defer func() {
		if r := recover(); r != nil {
			schema = nil
			err = fmt.Errorf("schema compilation panicked: %v", r)
		}
	}()

	if params == nil {
		// Default to empty object schema.
		params = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	if t, ok := params["type"].(string); ok && t != "object" {
		return nil, fmt.Errorf("tool schema root type must be \"object\", got %q", t)
	}
	b, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	// Use an absolute URI so the library never calls filepath.Abs → os.Getwd().
	// A relative URL like "schema.json" triggers os.Getwd() which can panic
	// in transient environments (e.g. deleted git worktrees).
	const schemaURI = "urn:evener:tool-schema"
	if addResource == nil && compile == nil {
		key := string(b)
		compiledSchemaMu.Lock()
		if cached, ok := compiledSchemaCache[key]; ok {
			compiledSchemaMu.Unlock()
			return cached, nil
		}
		compiledSchemaMu.Unlock()

		compiled, err := llm.CompileRegistryJSONSchema(schemaURI, b)
		if err != nil {
			return nil, err
		}
		compiledSchemaMu.Lock()
		compiledSchemaCache[key] = compiled
		compiledSchemaMu.Unlock()
		return compiled, nil
	}

	c := llm.NewClosedSchemaCompiler()
	if err := addResource(c, schemaURI, bytes.NewReader(b)); err != nil {
		return nil, err
	}
	return compile(c, schemaURI)
}

func toolValueToString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	default:
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}

// SynthesizedCallID names a tool call the provider left unnamed (Gemini omits
// ids). It mints the repo's own domain id for this (identifier's "call_"
// UUIDv7), the same one the Google adapter mints for the calls it receives
// unnamed. A hand-rolled id from the arguments alone would not be unique — two
// id-less calls with identical arguments would share it — and neither would a
// process-scoped counter, which resets on restart and so can reissue an id a
// resumed session already recorded. UUIDv7 cannot: it carries no process state.
// A shared id collapses the calls in the overlay's per-call map
// (internal/appoverlay), in the recorded item, and in the phone's transcript
// list key, so uniqueness is the whole point. Both synthesis sites (executeCall
// here and the session's prepareToolCall) mint through this one function. The
// id is minted once, at execution, and persisted, so a reload reads the
// recorded id rather than re-deriving one.
func SynthesizedCallID() string {
	return identifier.MustNewSyntheticCallID()
}
