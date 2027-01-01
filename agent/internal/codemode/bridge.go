package codemode

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

//go:embed bootstrap.js
var embeddedBootstrapJS string

const (
	// DefaultMaxUncompressedOutputBytes caps total streamed cell_output bytes
	// accepted per cell before dropping excess output with a truncation marker (8 MiB).
	DefaultMaxUncompressedOutputBytes = 8 << 20

	// DefaultMaxNestedToolCalls caps nested tools.* and artifacts.* calls per cell.
	DefaultMaxNestedToolCalls = 128

	// DefaultMaxLLMQueries caps single-shot llm.query calls per cell.
	DefaultMaxLLMQueries = 64

	// DefaultMaxLLMConcurrency caps concurrent in-flight llm.query calls per cell.
	DefaultMaxLLMConcurrency = 16

	// DefaultMaxLLMPromptChars caps the prompt length (in runes) of one llm.query call.
	DefaultMaxLLMPromptChars = 120_000

	// DefaultMaxAgentRuns caps agents.run / agents.spawn calls per cell.
	DefaultMaxAgentRuns = 64

	// DefaultMaxAgentConcurrency caps simultaneous in-flight agent calls per cell.
	DefaultMaxAgentConcurrency = 8

	// DefaultOutputTokens is the default projected output token budget for run_code.
	DefaultOutputTokens = 4_000

	// MaxCellOutputTokens is the hard ceiling for per-cell max_output_tokens so
	// callers cannot bypass output projection caps into conversation context.
	MaxCellOutputTokens = 16_000

	// DefaultTimeoutMS is the default per-cell execution timeout (5 minutes).
	DefaultTimeoutMS = 300_000

	// MaxTimeoutMS is the upper bound for per-cell execution timeout (30 minutes).
	MaxTimeoutMS = 1_800_000

	// MaxSleepMS caps a single host-backed sleep/setTimeout delay (10 minutes).
	MaxSleepMS = 600_000

	// DefaultCancelDrainTimeout bounds how long the host waits for a worker to
	// settle after cancel_cell before discarding the worker.
	DefaultCancelDrainTimeout = 500 * time.Millisecond

	// ManifestMaxChars bounds the compact L2 variable manifest footer appended
	// to run_code outputs.
	ManifestMaxChars = 500

	// maxRecordedPhases caps in-memory phase records retained per cell so
	// repeated phase() calls in a loop cannot grow host RAM unboundedly.
	maxRecordedPhases = 256

	// maxPhaseLabelBytes caps each recorded phase label in UTF-8 bytes.
	maxPhaseLabelBytes = 256
)

// ErrAgentsUnavailable is returned when agents.* is invoked on a host without
// inline delegate support wired.
var ErrAgentsUnavailable = errors.New("codemode: agents runtime unavailable")

// CellLimits configures per-cell execution and ingress bounds. Zero fields
// fall back to Default* constants.
type CellLimits struct {
	MaxOutstandingHostCalls    int
	MaxUncompressedOutputBytes int64
	MaxNestedToolCalls         int
	MaxLLMQueries              int
	MaxLLMConcurrency          int
	MaxLLMPromptChars          int
	MaxAgentRuns               int
	MaxAgentConcurrency        int
	DefaultOutputTokens        int
	MaxOutputTokens            int
	DefaultTimeoutMS           int
	MaxTimeoutMS               int
	CancelDrainTimeout         time.Duration
}

func (l CellLimits) withDefaults() CellLimits {
	if l.MaxOutstandingHostCalls <= 0 {
		l.MaxOutstandingHostCalls = codemodewire.MaxOutstandingHostCalls
	}
	if l.MaxUncompressedOutputBytes <= 0 {
		l.MaxUncompressedOutputBytes = DefaultMaxUncompressedOutputBytes
	}
	if l.MaxNestedToolCalls <= 0 {
		l.MaxNestedToolCalls = DefaultMaxNestedToolCalls
	}
	if l.MaxLLMQueries <= 0 {
		l.MaxLLMQueries = DefaultMaxLLMQueries
	}
	if l.MaxLLMConcurrency <= 0 {
		l.MaxLLMConcurrency = DefaultMaxLLMConcurrency
	}
	if l.MaxLLMPromptChars <= 0 {
		l.MaxLLMPromptChars = DefaultMaxLLMPromptChars
	}
	if l.MaxAgentRuns <= 0 {
		l.MaxAgentRuns = DefaultMaxAgentRuns
	}
	if l.MaxAgentConcurrency <= 0 {
		l.MaxAgentConcurrency = DefaultMaxAgentConcurrency
	}
	if l.DefaultOutputTokens <= 0 {
		l.DefaultOutputTokens = DefaultOutputTokens
	}
	if l.MaxOutputTokens <= 0 {
		l.MaxOutputTokens = MaxCellOutputTokens
	}
	if l.DefaultTimeoutMS <= 0 {
		l.DefaultTimeoutMS = DefaultTimeoutMS
	}
	if l.MaxTimeoutMS <= 0 {
		l.MaxTimeoutMS = MaxTimeoutMS
	}
	if l.CancelDrainTimeout <= 0 {
		l.CancelDrainTimeout = DefaultCancelDrainTimeout
	}
	return l
}

// FSHostError is one Node-shaped fs failure: Code is the errno name the JS
// runtime surfaces as err.code (ENOENT, ENOTDIR, EISDIR, EACCES, ...) and
// Message the full human-readable line.
type FSHostError struct {
	Code    string
	Message string
}

func (e *FSHostError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// BridgeMedia carries a binary image or PDF attachment returned by a nested
// tool call (such as read_file) for single-attachment forwarding via image().
type BridgeMedia struct {
	Data       []byte
	MediaType  string
	Prompt     string
	SourcePath string
}

// BridgeSettledJob records a terminal job observation surfaced by a nested
// tool call for conservative outer-round settlement.
type BridgeSettledJob struct {
	JobID  string `json:"job_id"`
	Status string `json:"status"`
}

// BridgeToolRequest describes one tools.<name>(args) host RPC.
type BridgeToolRequest struct {
	CallID        string
	Name          string
	Args          json.RawMessage
	Phase         string
	OrderTicket   *NestedCallTicket
	PauseTimer    func(bool)
	ExtendTimeout func(minRemaining time.Duration)
	OnHookStop    func(reason string)
}

// ToolOrderEnqueuer may optionally be implemented by a BridgeHost to reserve
// FIFO read/write scheduling slots synchronously in host_call frame arrival order.
type ToolOrderEnqueuer interface {
	EnqueueTool(canonicalName string) *NestedCallTicket
}

// BridgeToolResult holds the settled outcome of one nested tool invocation.
type BridgeToolResult struct {
	OK              bool
	Value           any
	ErrorCode       string
	ErrorMessage    string
	StructuredError any
	ArtifactRef     string
	BreakerHint     string
	SettledJob      *BridgeSettledJob
	LaunchedHandle  string
	Media           *BridgeMedia
	HookStopped     bool
	HookStopReason  string
	Record          schema.CodeToolCallRecord
}

type artifactWireArgs struct {
	Op           string `json:"op"`
	Ref          string `json:"ref"`
	OffsetBytes  *int64 `json:"offsetBytes"` //nolint:tagliatelle // JS artifacts.* API contract is camelCase
	MaxBytes     int    `json:"maxBytes"`    //nolint:tagliatelle // JS artifacts.* API contract is camelCase
	StartLine    int    `json:"startLine"`   //nolint:tagliatelle // JS artifacts.* API contract is camelCase
	Count        int    `json:"count"`
	Pattern      string `json:"pattern"`
	Limit        int    `json:"limit"`
	IgnoreCase   bool   `json:"ignoreCase"`   //nolint:tagliatelle // JS artifacts.* API contract is camelCase
	ContextLines int    `json:"contextLines"` //nolint:tagliatelle // JS artifacts.* API contract is camelCase
	Phase        string `json:"phase"`
}

func decodeArtifactArgs(data []byte) (artifactWireArgs, error) {
	var raw artifactWireArgs
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return artifactWireArgs{}, err
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		if err == nil {
			return artifactWireArgs{}, errors.New("unexpected trailing JSON value")
		}
		return artifactWireArgs{}, err
	}
	return raw, nil
}

// BridgeArtifactRequest describes one artifacts.* host RPC.
type BridgeArtifactRequest struct {
	CallID       string
	Op           string // "stat" | "read" | "lines" | "search" | "list" | "last"
	Ref          string
	OffsetBytes  int64
	OffsetSet    bool
	MaxBytes     int
	StartLine    int
	Count        int
	Pattern      string
	Limit        int
	IgnoreCase   bool
	ContextLines int
	Phase        string
	OrderTicket  *NestedCallTicket
	OnHookStop   func(reason string)
}

// ApplyHookUpdatedInput applies a read_transcript PreToolUse updatedInput
// payload to the artifact request, validating concrete refs and integer bounds
// and updating the selector backing ref when one is present.
func (r *BridgeArtifactRequest) ApplyHookUpdatedInput(backingRef *string, initialHookRef string, rawArgs json.RawMessage) error {
	var updated map[string]any
	if err := json.Unmarshal(rawArgs, &updated); err != nil {
		return fmt.Errorf("invalid_request: invalid hook updatedInput JSON: %w", err)
	}
	parseNonNegInt64 := func(key string, v any) (int64, error) {
		f, ok := v.(float64)
		if !ok || f < 0 || f != float64(int64(f)) {
			return 0, fmt.Errorf("invalid_request: %s must be a non-negative integer", key)
		}
		return int64(f), nil
	}
	for k, v := range updated {
		if v == nil {
			continue
		}
		switch k {
		case "intent":
			if _, ok := v.(string); !ok {
				return errors.New("invalid_request: intent must be a string")
			}
		case "transcript_ref":
			s, ok := v.(string)
			if !ok {
				return errors.New("invalid_request: transcript_ref must be a string")
			}
			if r.Op == "list" {
				return fmt.Errorf("invalid_request: transcript_ref rewrite cannot be honored by artifacts.%s", r.Op)
			}
			s = NormalizeArtifactsRef(s)
			if backingRef != nil && *backingRef == "" && isCallResultRef(initialHookRef) && s == initialHookRef {
				continue
			}
			if !IsConcreteArtifactsRef(s) {
				return errors.New("invalid_request: PreToolUse updatedInput.transcript_ref must be a concrete artifact:<id> or job:<job_id>")
			}
			if backingRef != nil {
				*backingRef = s
			} else {
				r.Ref = s
			}
		case "offset_bytes":
			off, err := parseNonNegInt64(k, v)
			if err != nil {
				return err
			}
			if r.Op != "read" && r.Op != "search" && r.Op != "last" {
				if off != 0 {
					return fmt.Errorf("invalid_request: offset_bytes rewrite cannot be honored by artifacts.%s", r.Op)
				}
				continue
			}
			r.OffsetBytes = off
			r.OffsetSet = true
		case "output_match":
			s, ok := v.(string)
			if !ok {
				return errors.New("invalid_request: output_match must be a string")
			}
			if r.Op != "search" {
				if s != "" {
					return fmt.Errorf("invalid_request: output_match rewrite cannot be honored by artifacts.%s", r.Op)
				}
				continue
			}
			r.Pattern = s
		case "context_lines":
			cl, err := parseNonNegInt64(k, v)
			if err != nil {
				return err
			}
			if r.Op != "search" {
				if cl != 0 {
					return fmt.Errorf("invalid_request: context_lines rewrite cannot be honored by artifacts.%s", r.Op)
				}
				continue
			}
			r.ContextLines = int(cl)
		default:
			return fmt.Errorf("invalid_request: hook updatedInput field %q cannot be honored by artifacts.%s", k, r.Op)
		}
	}
	return nil
}

// ReadTranscriptHookInput returns the canonical read_transcript tool input
// presented to hooks for this artifact request and its initial ref for
// PreToolUse updatedInput validation.
func (r BridgeArtifactRequest) ReadTranscriptHookInput(preResolved *ResultEntry, backingRef string) (map[string]any, string) {
	hookArgs := map[string]any{}
	initialHookRef := ""
	switch {
	case r.Op == "list":
	case preResolved != nil:
		if backingRef != "" {
			initialHookRef = backingRef
		} else {
			initialHookRef = preResolved.callRef()
		}
		hookArgs["transcript_ref"] = initialHookRef
	case r.Op == "last":
		if r.Ref != "" {
			hookArgs["tool"] = r.Ref
		}
	default:
		initialHookRef = r.Ref
		hookArgs["transcript_ref"] = r.Ref
	}
	if (r.Op == "read" || r.Op == "search") && (r.OffsetSet || r.OffsetBytes > 0) {
		hookArgs["offset_bytes"] = r.OffsetBytes
	}
	if r.Op == "search" {
		hookArgs["output_match"] = r.Pattern
		if r.ContextLines > 0 {
			hookArgs["context_lines"] = r.ContextLines
		}
	}
	return hookArgs, initialHookRef
}

// NormalizeArtifactsRef trims a ref and expands a bare job id to its job: form.
func NormalizeArtifactsRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "job_") {
		return "job:" + ref
	}
	return ref
}

// IsCanonicalJobRef reports whether ref is a non-empty job:<job_id> reference.
func IsCanonicalJobRef(ref string) bool {
	rest, ok := strings.CutPrefix(ref, "job:")
	return ok && strings.TrimSpace(rest) != ""
}

// IsConcreteArtifactsRef reports whether ref names a concrete artifact or job.
func IsConcreteArtifactsRef(ref string) bool {
	return transcripttool.ValidArtifactRef(ref) || IsCanonicalJobRef(ref)
}

// isCallResultRef reports whether ref is a non-empty call:<tool_call_id> reference.
func isCallResultRef(ref string) bool {
	rest, ok := strings.CutPrefix(ref, "call:")
	return ok && strings.TrimSpace(rest) != ""
}

// IsSelectorArtifactsRef reports whether ref selects an outer tool result.
func IsSelectorArtifactsRef(ref string) bool {
	return ref == "last" || strings.HasPrefix(ref, "last:") || isCallResultRef(ref)
}

// BridgeFSRequest describes one confined Node fs.* host RPC.
type BridgeFSRequest struct {
	CallID      string
	Payload     codemodewire.FSCallPayload
	OrderTicket *NestedCallTicket
	OnHookStop  func(reason string)
}

// ArtifactHostError allows BridgeHost.ArtifactOp implementations to report a
// structured ToolError code (e.g., "rejected" for PreToolUse hook denial).
type ArtifactHostError struct {
	Code    string
	Message string
}

func (e *ArtifactHostError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// BridgeLLMRequest describes one llm.query host RPC.
type BridgeLLMRequest struct {
	QueryID         string
	Prompt          string
	System          string
	Model           string
	ReasoningEffort string
	Schema          map[string]any
	MaxTokens       int
	Repair          *bool
	Intent          string
	Phase           string
}

// BridgeLLMResult holds the settled outcome of one llm.query call.
type BridgeLLMResult struct {
	Text           string
	Data           any
	HasSchema      bool
	RequestedRoute string
	ActualRoute    string
	AttemptGroupID string
	Usage          llm.Usage
	DurationMS     int64
	Err            error
}

// BridgeAgentRunRequest describes one agents.run or agents.spawn host RPC.
type BridgeAgentRunRequest struct {
	Prompt              string              `json:"prompt"`
	AgentType           string              `json:"agent_type,omitempty"`
	Model               string              `json:"model,omitempty"`
	ReasoningEffort     string              `json:"reasoning_effort,omitempty"`
	DelegationAllowance *int                `json:"delegation_allowance,omitempty"`
	Schema              map[string]any      `json:"schema,omitempty"`
	Isolation           string              `json:"isolation,omitempty"`
	Tools               []string            `json:"tools,omitempty"`
	Sandbox             string              `json:"sandbox,omitempty"`
	TimeoutMS           int                 `json:"timeout_ms,omitempty"`
	Intent              string              `json:"intent,omitempty"`
	Phase               string              `json:"phase,omitempty"`
	OnHookStop          func(reason string) `json:"-"`
}

// BridgeAgentSendRequest describes one agents.send host RPC resuming a settled
// inline delegate with a follow-up message.
type BridgeAgentSendRequest struct {
	DelegateID string              `json:"delegate_id"`
	Message    string              `json:"message"`
	TimeoutMS  int                 `json:"timeout_ms,omitempty"`
	Intent     string              `json:"intent,omitempty"`
	Phase      string              `json:"phase,omitempty"`
	OnHookStop func(reason string) `json:"-"`
}

// BridgeAgentSpawnResult is returned by BridgeHost.AgentSpawn.
type BridgeAgentSpawnResult struct {
	ID            string `json:"id"`
	TranscriptRef string `json:"transcript_ref"`
}

// BridgeAgentResult is returned by BridgeHost.AgentRun and BridgeHost.AgentWait.
type BridgeAgentResult struct {
	DelegateID      string                      `json:"delegate_id"`
	Status          string                      `json:"status"`
	Text            string                      `json:"text"`
	Data            any                         `json:"data,omitempty"`
	StructuredValid bool                        `json:"structured_valid,omitempty"`
	ArtifactsDir    string                      `json:"artifacts_dir,omitempty"`
	TranscriptRef   string                      `json:"transcript_ref,omitempty"`
	Worktree        string                      `json:"worktree,omitempty"`
	Usage           llm.Usage                   `json:"usage"`
	Warnings        []string                    `json:"warnings,omitempty"`
	DurationMS      int64                       `json:"-"`
	Record          *schema.CodeAgentCallRecord `json:"-"`
}

// BridgeHost provides the session-side callbacks invoked by ExecuteCell.
type BridgeHost interface {
	ExecTool(ctx context.Context, req BridgeToolRequest) BridgeToolResult
	ArtifactOp(ctx context.Context, req BridgeArtifactRequest) (any, error)
	LLMQuery(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult
	AgentRun(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error)
	AgentSpawn(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentSpawnResult, error)
	AgentSend(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error)
	AgentWait(ctx context.Context, id string) (BridgeAgentResult, error)
	AgentStop(ctx context.Context, id string) (any, error)
	OnPhase(phase string, timestampMS int64)
	OnLog(message, phase string)
	RetainArtifact(data []byte) (string, error)
	FSOp(ctx context.Context, req BridgeFSRequest) (any, error)
}

// CellRequest configures one run_code cell execution over an acquired WorkerLease.
type CellRequest struct {
	CellID          string
	OuterCallID     string
	CellGen         uint64
	Code            string
	TimeoutMS       int
	MaxOutputTokens int
	OutputLimit     schema.ToolOutputLimit

	Lease     *WorkerLease
	Host      BridgeHost
	Catalog   *Catalog
	Workspace *WorkspaceStore
	Limits    CellLimits
	Clock     clock.Clock
}

// CellResult carries the projected output, structured execution evidence,
// workspace checkpoint generation, and worker disposition produced by
// ExecuteCell.
type CellResult struct {
	OK                    bool
	Status                string // "completed" | "error" | "timeout" | "canceled"
	Output                string
	FullOutput            string
	ErrorCode             string
	ErrorMessage          string
	WorkspaceGenID        string
	WorkspaceManifest     string
	DurationMS            int64
	DiscardWorker         bool
	HookStopped           bool
	HookStopReason        string
	OutputCappedAtIngress bool
	Truncated             bool
	TruncatedBy           tool.TruncationReason
	RetentionFailed       bool
	RetainedArtifactRef   string
	ForwardedMedia        *BridgeMedia
	SettledJobs           []BridgeSettledJob
	LaunchedHandles       []string
	Evidence              schema.CodeCallEvidence
}

// BuildInitOptions constructs cold-worker InitOptions containing the embedded
// bootstrap JS and, when store holds an active head, its workspace snapshot
// and streaming blob restoration closure.
func BuildInitOptions(store *WorkspaceStore) (InitOptions, error) {
	opts := InitOptions{
		Payload: codemodewire.InitPayload{
			BootstrapJS: embeddedBootstrapJS,
		},
	}
	if store == nil {
		return opts, nil
	}
	genID, snap, err := store.ActiveHead()
	if err != nil {
		return InitOptions{}, err
	}
	if genID == "" || len(snap) == 0 {
		return opts, nil
	}
	refs := extractSnapshotBlobRefs(snap)
	opts.Payload.WorkspaceSnapshot = snap
	if len(refs) == 0 {
		return opts, nil
	}
	ids := make([]string, len(refs))
	for i, ref := range refs {
		ids[i] = ref.ID
	}
	opts.Payload.BlobIDs = ids
	opts.StreamBlobs = func(ctx context.Context, writeFrame func(codemodewire.Frame) error, epoch uint64) error {
		for _, ref := range refs {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			data, err := store.ReadBlob(ref.ID)
			if err != nil {
				return err
			}
			total := len(data)
			seq := 0
			for offset := 0; offset < total || seq == 0; {
				if ctx != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				end := min(offset+codemodewire.MaxBlobChunkBytes, total)
				chunk := data[offset:end]
				offset = end
				frame, err := codemodewire.NewFrame(codemodewire.FrameBlobChunk, epoch, 0, "", codemodewire.BlobChunkPayload{
					BlobID:     ref.ID,
					Kind:       ref.Kind,
					Seq:        seq,
					DataBase64: base64.StdEncoding.EncodeToString(chunk),
					TotalBytes: total,
					EOF:        offset >= total,
				})
				if err != nil {
					return err
				}
				if err := writeFrame(frame); err != nil {
					return err
				}
				seq++
			}
		}
		return nil
	}
	return opts, nil
}

type blobRestoreRef struct {
	ID   string
	Kind string
}

func extractSnapshotBlobRefs(snap []byte) []blobRestoreRef {
	var env struct {
		Blobs []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"blobs"`
	}
	if json.Unmarshal(snap, &env) != nil || len(env.Blobs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(env.Blobs))
	refs := make([]blobRestoreRef, 0, len(env.Blobs))
	for _, b := range env.Blobs {
		if b.ID == "" || seen[b.ID] {
			continue
		}
		kind := b.Kind
		if kind == "" {
			kind = "string"
		}
		seen[b.ID] = true
		refs = append(refs, blobRestoreRef{ID: b.ID, Kind: kind})
	}
	return refs
}

// rewriteSnapshotBlobIDs replaces worker-local blob IDs in the structured-clone
// snapshot envelope with daemon-computed SHA-256 hashes using encoding/json and
// json.RawMessage so user strings and tuple keys stay raw JSON (preserving
// unpaired UTF-16 surrogate escapes like \ud83d emitted by QuickJS).
func rewriteSnapshotBlobIDs(snap []byte, idToHash map[string]string) ([]byte, error) {
	if len(idToHash) == 0 {
		return snap, nil
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(snap, &env); err != nil {
		return nil, fmt.Errorf("decode snapshot for blob hash rewrite: %w", err)
	}
	changed := false

	if rawBlobs, ok := env["blobs"]; ok {
		var blobs []map[string]json.RawMessage
		if err := json.Unmarshal(rawBlobs, &blobs); err != nil {
			return nil, fmt.Errorf("decode snapshot blobs for blob hash rewrite: %w", err)
		}
		blobsChanged := false
		for i := range blobs {
			if rewriteRawStringID(blobs[i], "id", idToHash) {
				blobsChanged = true
			}
		}
		if blobsChanged {
			enc, err := codemodewire.MarshalNoEscapeHTML(blobs)
			if err != nil {
				return nil, fmt.Errorf("encode snapshot blobs for blob hash rewrite: %w", err)
			}
			env["blobs"] = enc
			changed = true
		}
	}

	if rawBindings, ok := env["bindings"]; ok {
		var bindings [][]json.RawMessage
		if err := json.Unmarshal(rawBindings, &bindings); err != nil {
			return nil, fmt.Errorf("decode snapshot bindings for blob hash rewrite: %w", err)
		}
		bindingsChanged := false
		for i := range bindings {
			if len(bindings[i]) < 2 {
				continue
			}
			rewritten, valChanged, err := rewriteEncodedCloneValue(bindings[i][1], idToHash)
			if err != nil {
				return nil, fmt.Errorf("decode snapshot binding for blob hash rewrite: %w", err)
			}
			if valChanged {
				bindings[i][1] = rewritten
				bindingsChanged = true
			}
		}
		if bindingsChanged {
			enc, err := codemodewire.MarshalNoEscapeHTML(bindings)
			if err != nil {
				return nil, fmt.Errorf("encode snapshot bindings for blob hash rewrite: %w", err)
			}
			env["bindings"] = enc
			changed = true
		}
	}

	if !changed {
		return snap, nil
	}
	out, err := codemodewire.MarshalNoEscapeHTML(env)
	if err != nil {
		return nil, fmt.Errorf("encode snapshot for blob hash rewrite: %w", err)
	}
	return out, nil
}

func rewriteRawStringID(obj map[string]json.RawMessage, key string, idToHash map[string]string) bool {
	rawVal, ok := obj[key]
	if !ok {
		return false
	}
	var id string
	if json.Unmarshal(rawVal, &id) != nil {
		return false
	}
	hash, mapped := idToHash[id]
	if !mapped {
		return false
	}
	enc, err := json.Marshal(hash)
	if err != nil {
		return false
	}
	obj[key] = enc
	return true
}

func rewriteEncodedCloneValue(raw json.RawMessage, idToHash map[string]string) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return raw, false, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false, err
	}
	rawTag, hasTag := obj["$t"]
	if !hasTag {
		return raw, false, nil
	}
	var tag string
	if err := json.Unmarshal(rawTag, &tag); err != nil {
		return nil, false, err
	}

	changed := false
	switch tag {
	case "blob":
		if rewriteRawStringID(obj, "blob_id", idToHash) {
			changed = true
		}
		if rewriteRawStringID(obj, "id", idToHash) {
			changed = true
		}
	case "arr", "set":
		rawElems, ok := obj["v"]
		if !ok {
			return raw, false, nil
		}
		var elems []json.RawMessage
		if err := json.Unmarshal(rawElems, &elems); err != nil {
			return nil, false, err
		}
		for i := range elems {
			rewritten, elemChanged, err := rewriteEncodedCloneValue(elems[i], idToHash)
			if err != nil {
				return nil, false, err
			}
			if elemChanged {
				elems[i] = rewritten
				changed = true
			}
		}
		if changed {
			enc, err := codemodewire.MarshalNoEscapeHTML(elems)
			if err != nil {
				return nil, false, err
			}
			obj["v"] = enc
		}
	case "obj", "map", "sarr":
		rawEntries, ok := obj["e"]
		if !ok {
			return raw, false, nil
		}
		var entries [][]json.RawMessage
		if err := json.Unmarshal(rawEntries, &entries); err != nil {
			return nil, false, err
		}
		for i := range entries {
			if tag == "map" && len(entries[i]) >= 1 {
				rewritten, keyChanged, err := rewriteEncodedCloneValue(entries[i][0], idToHash)
				if err != nil {
					return nil, false, err
				}
				if keyChanged {
					entries[i][0] = rewritten
					changed = true
				}
			}
			if len(entries[i]) >= 2 {
				rewritten, valChanged, err := rewriteEncodedCloneValue(entries[i][1], idToHash)
				if err != nil {
					return nil, false, err
				}
				if valChanged {
					entries[i][1] = rewritten
					changed = true
				}
			}
		}
		if changed {
			enc, err := codemodewire.MarshalNoEscapeHTML(entries)
			if err != nil {
				return nil, false, err
			}
			obj["e"] = enc
		}
	case "u8v":
		rawBuf, ok := obj["buf"]
		if !ok {
			return raw, false, nil
		}
		rewritten, bufChanged, err := rewriteEncodedCloneValue(rawBuf, idToHash)
		if err != nil {
			return nil, false, err
		}
		if bufChanged {
			obj["buf"] = rewritten
			changed = true
		}
	default:
		return raw, false, nil
	}

	if !changed {
		return raw, false, nil
	}
	out, err := codemodewire.MarshalNoEscapeHTML(obj)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

type pauseableTimer struct {
	clk         clock.Clock
	mu          sync.Mutex
	remaining   time.Duration
	startedAt   time.Time
	running     bool
	stopped     bool
	pausedCount int
	gen         uint64
	timer       clock.Timer
	onExpire    func()
}

func newPauseableTimer(clk clock.Clock, d time.Duration, onExpire func()) *pauseableTimer {
	t := &pauseableTimer{
		clk:       clk,
		remaining: d,
		onExpire:  onExpire,
	}
	t.Start()
	return t
}

func (t *pauseableTimer) Start() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.running || t.pausedCount > 0 {
		return
	}
	t.armLocked()
}

func (t *pauseableTimer) armLocked() {
	if t.remaining <= 0 {
		t.stopped = true
		go t.onExpire()
		return
	}
	t.running = true
	t.startedAt = t.clk.Now()
	t.gen++
	gen := t.gen
	t.timer = t.clk.AfterFunc(t.remaining, func() {
		t.mu.Lock()
		if t.stopped || !t.running || t.gen != gen {
			t.mu.Unlock()
			return
		}
		t.stopped = true
		t.running = false
		t.remaining = 0
		t.mu.Unlock()
		t.onExpire()
	})
}

func (t *pauseableTimer) Pause(pause bool) {
	if t == nil {
		return
	}
	var fireNow func()
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	if pause {
		t.pausedCount++
		if t.pausedCount == 1 && t.running {
			t.gen++
			if t.timer != nil {
				t.timer.Stop()
				t.timer = nil
			}
			elapsed := max(t.clk.Now().Sub(t.startedAt), 0)
			t.remaining = max(t.remaining-elapsed, 0)
			t.running = false
		}
	} else if t.pausedCount > 0 {
		t.pausedCount--
		if t.pausedCount == 0 && !t.running {
			if t.remaining <= 0 {
				t.stopped = true
				fireNow = t.onExpire
			} else {
				t.armLocked()
			}
		}
	}
	t.mu.Unlock()
	if fireNow != nil {
		fireNow()
	}
}

func (t *pauseableTimer) Stop() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.stopped = true
	t.running = false
	t.gen++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
}

func (t *pauseableTimer) ExtendToAtLeast(minRemaining, maxRemaining time.Duration) (bool, time.Duration) {
	if t == nil || minRemaining <= 0 || maxRemaining <= 0 {
		return false, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return false, 0
	}
	target := min(minRemaining, maxRemaining)
	curRem := t.remaining
	if t.running {
		elapsed := max(t.clk.Now().Sub(t.startedAt), 0)
		curRem = max(t.remaining-elapsed, 0)
	}
	if target <= curRem {
		return false, curRem
	}
	t.remaining = target
	if t.running {
		t.gen++
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
		t.armLocked()
	}
	return true, target
}

type frameRead struct {
	frame codemodewire.Frame
	err   error
}

type hostReply struct {
	reqID       string
	toolName    string
	artifactRef string
	payload     codemodewire.HostResponsePayload
}

type blobUploadResult struct {
	hash    string
	bytes   int64
	created bool
	err     error
}

type inboundBlobStream struct {
	pw      *io.PipeWriter
	done    chan blobUploadResult
	nextSeq int
	closed  bool
}

// cellRun carries the state shared by the stages of one ExecuteCell call.
type cellRun struct {
	outerTurnCtx context.Context
	req          CellRequest
	clk          clock.Clock
	limits       CellLimits
	startTime    time.Time
	res          CellResult

	timeoutMS          int
	effectiveTimeoutMS atomic.Int64
	maxOutputTokens    int
	cellGen            uint64
	epoch              uint64
	evalReqID          string

	cellCtx         context.Context
	cellCancel      context.CancelFunc
	reacquireCtx    context.Context
	reacquireCancel context.CancelFunc

	hookStopCh         chan string
	hookStopOnce       sync.Once
	hookStoppedFlag    atomic.Bool
	hookStopReasonMu   sync.Mutex
	hookStopReasonText string

	timedOutFlag atomic.Bool
	timeoutCh    chan struct{}
	timer        *pauseableTimer

	frameCh    chan frameRead
	stopRead   chan struct{}
	readerDone chan struct{}

	replyCh    chan hostReply
	loopDone   chan struct{}
	hostCallWG sync.WaitGroup
	blobWG     sync.WaitGroup

	stateMu         sync.Mutex
	phaseRing       []schema.CodePhaseRecord
	phaseHead       int
	omittedPhases   int
	toolCalls       []schema.CodeToolCallRecord
	llmCalls        []schema.CodeLLMCallRecord
	agentCalls      []schema.CodeAgentCallRecord
	settledJobs     []BridgeSettledJob
	launchedHandles []string
	mediaHandles    map[string]*BridgeMedia
	chosenMedia     *BridgeMedia
	mediaSeq        atomic.Uint64
	querySeq        atomic.Uint64
	nestedToolCount int
	llmQueryCount   int
	agentRunCount   int
	llmSem          chan struct{}
	agentSem        chan struct{}
	inFlightLabels  map[string]string
	agentWaitCalls  atomic.Int32

	outputBuf    strings.Builder
	outputBytes  int64
	outputCapped bool
	inFlight     int

	blobStreams         map[string]*inboundBlobStream
	completedBlobs      map[string]string // workerBlobID -> daemon SHA-256 hex
	newlyPublishedBlobs []string
	totalBlobBytes      int64
	blobUploadErr       error

	donePayload   codemodewire.CellDonePayload
	gotCellDone   bool
	pipeErr       error
	timedOut      bool
	outerCanceled bool
	hookStopped   bool
	hookReason    string
}

// prepareCellExecution validates the request, derives the per-cell budget,
// and creates the cell and reacquire contexts.
func prepareCellExecution(outerTurnCtx context.Context, req CellRequest) (*cellRun, bool) {
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	clk := req.Clock
	if clk == nil {
		clk = clock.Real()
	}
	limits := req.Limits.withDefaults()
	startTime := clk.Now()

	run := &cellRun{
		outerTurnCtx: outerTurnCtx,
		req:          req,
		clk:          clk,
		limits:       limits,
		startTime:    startTime,
		res: CellResult{
			Evidence: schema.CodeCallEvidence{
				OuterCallID: req.OuterCallID,
				CellID:      req.CellID,
			},
		},
	}
	if req.Lease == nil || req.Host == nil {
		run.failCell("unavailable", "code worker lease or bridge host unavailable", false)
		return run, false
	}

	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = limits.DefaultTimeoutMS
	}
	timeoutMS = min(timeoutMS, limits.MaxTimeoutMS)
	run.effectiveTimeoutMS.Store(int64(timeoutMS))

	maxOutputTokens := req.MaxOutputTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = limits.DefaultOutputTokens
	}
	maxOutputTokens = min(maxOutputTokens, limits.MaxOutputTokens)

	cellGen := req.CellGen
	if cellGen == 0 {
		cellGen = 1
	}
	epoch := req.Lease.WorkerEpoch()
	evalReqID := fmt.Sprintf("cell_%d_%d", epoch, cellGen)

	cellCtx, cellCancel := context.WithCancel(outerTurnCtx)
	// reacquireCtx wakes a goroutine blocked reacquiring the CPU permit as soon
	// as the cell stops, times out, or a hook asks it to stop.
	reacquireCtx, reacquireCancel := context.WithCancel(cellCtx)

	run.timeoutMS = timeoutMS
	run.maxOutputTokens = maxOutputTokens
	run.cellGen = cellGen
	run.epoch = epoch
	run.evalReqID = evalReqID
	run.cellCtx = cellCtx
	run.cellCancel = cellCancel
	run.reacquireCtx = reacquireCtx
	run.reacquireCancel = reacquireCancel
	return run, true
}

func (r *cellRun) failCell(code, msg string, discard bool) {
	r.res.Status = "error"
	r.res.DiscardWorker = discard
	r.res.ErrorCode = code
	r.res.ErrorMessage = msg
	r.res.Output = msg
	r.res.FullOutput = msg
	r.res.Evidence.Status = r.res.Status
}

func (r *cellRun) startEvalFrame() bool {
	evalFrame, err := codemodewire.NewFrame(codemodewire.FrameEvalCell, r.epoch, r.cellGen, r.evalReqID, codemodewire.EvalCellPayload{
		Code: r.req.Code,
	})
	if err != nil {
		r.cellCancel()
		r.failCell("protocol_error", err.Error(), false)
		return false
	}
	if err := r.req.Lease.WriteFrame(evalFrame); err != nil {
		r.cellCancel()
		r.failCell(classifyLeaseError(err), err.Error(), true)
		return false
	}
	return true
}

func (r *cellRun) notifyHookStop(reason string) {
	r.hookStopOnce.Do(func() {
		r.hookStopReasonMu.Lock()
		r.hookStopReasonText = reason
		r.hookStopReasonMu.Unlock()
		r.hookStoppedFlag.Store(true)
		r.reacquireCancel()
		r.hookStopCh <- reason
	})
}

func (r *cellRun) readHookStopReason() string {
	r.hookStopReasonMu.Lock()
	defer r.hookStopReasonMu.Unlock()
	return r.hookStopReasonText
}

func (r *cellRun) startTimer() {
	var timeoutOnce sync.Once
	r.timeoutCh = make(chan struct{})
	r.timer = newPauseableTimer(r.clk, time.Duration(r.timeoutMS)*time.Millisecond, func() {
		r.timedOutFlag.Store(true)
		r.reacquireCancel()
		timeoutOnce.Do(func() {
			close(r.timeoutCh)
		})
	})
}

func (r *cellRun) startFrameReader() {
	r.frameCh = make(chan frameRead, 32)
	r.stopRead = make(chan struct{})
	r.readerDone = make(chan struct{})
	go func() {
		defer close(r.readerDone)
		for {
			f, readErr := r.req.Lease.ReadFrame()
			if readErr != nil {
				select {
				case r.frameCh <- frameRead{err: readErr}:
				case <-r.stopRead:
				}
				return
			}
			select {
			case r.frameCh <- frameRead{frame: f}:
			case <-r.stopRead:
				return
			}
			if f.Type == codemodewire.FrameCellDone && f.WorkerEpoch == r.epoch && f.CellGen == r.cellGen {
				return
			}
		}
	}()
}

// ExecuteCell runs one JavaScript cell on req.Lease, multiplexing streamed
// output, blob uploads, and host calls (`phase`, `log`, `sleep`), then stages
// the resulting workspace generation and projects the output within budget.
func ExecuteCell(outerTurnCtx context.Context, req CellRequest) CellResult {
	run, ok := prepareCellExecution(outerTurnCtx, req)
	if !ok {
		return run.res
	}
	defer run.reacquireCancel()
	if !run.startEvalFrame() {
		return run.res
	}
	run.startTimer()
	run.startFrameReader()
	run.initHostCallState()
	run.runLoop()
	cancelledInFlight := run.settleCell()
	run.applyOutcome(cancelledInFlight)
	checkpointWarning := run.stageWorkspaceCheckpoint()
	run.finishOutput(checkpointWarning)
	return run.res
}

func (r *cellRun) initHostCallState() {
	r.replyCh = make(chan hostReply, r.limits.MaxOutstandingHostCalls+8)
	r.loopDone = make(chan struct{})
	r.hookStopCh = make(chan string, 1)
	r.phaseRing = make([]schema.CodePhaseRecord, 0, maxRecordedPhases)
	r.mediaHandles = make(map[string]*BridgeMedia)
	r.llmSem = make(chan struct{}, r.limits.MaxLLMConcurrency)
	r.agentSem = make(chan struct{}, r.limits.MaxAgentConcurrency)
	r.inFlightLabels = make(map[string]string)
	r.blobStreams = make(map[string]*inboundBlobStream)
	r.completedBlobs = make(map[string]string) // workerBlobID -> daemon SHA-256 hex
}

func (r *cellRun) runLoop() {
loop:
	for {
		// Release the CPU permit while the worker VM is suspended awaiting an
		// agent_run or agent_wait reply and no inbound/outbound frames are
		// immediately ready, so a recursive run_code child on the same pool can
		// acquire it instead of deadlocking.
		if r.agentWaitCalls.Load() > 0 && r.inFlight > 0 && len(r.frameCh) == 0 && len(r.replyCh) == 0 && r.req.Lease.HasCPUPermit() {
			r.req.Lease.ReleaseCPUPermit()
		}

		select {
		case fr := <-r.frameCh:
			if fr.err != nil {
				r.pipeErr = fr.err
				break loop
			}
			f := fr.frame
			if f.WorkerEpoch != r.epoch || f.CellGen != r.cellGen {
				continue
			}
			switch f.Type {
			case codemodewire.FrameCellOutput:
				var out codemodewire.CellOutputPayload
				if codemodewire.DecodePayload(f, &out) == nil {
					appendBoundedOutput(&r.outputBuf, &r.outputBytes, &r.outputCapped, r.limits.MaxUncompressedOutputBytes, out.Data, out.Continuation)
				}
			case codemodewire.FrameBlobChunk:
				var ch codemodewire.BlobChunkPayload
				if err := codemodewire.DecodePayload(f, &ch); err != nil {
					r.blobUploadErr = err
				} else {
					r.handleBlobChunk(ch)
				}
			case codemodewire.FrameHostCall:
				r.dispatchHostCall(f)
			case codemodewire.FrameCellDone:
				if r.hookStoppedFlag.Load() {
					r.hookStopped = true
					r.hookReason = r.readHookStopReason()
					break loop
				}
				if err := codemodewire.DecodePayload(f, &r.donePayload); err != nil {
					r.pipeErr = err
				} else {
					r.gotCellDone = true
				}
				break loop
			}

		case rep := <-r.replyCh:
			if r.inFlight > 0 {
				r.inFlight--
			}
			if r.hookStoppedFlag.Load() {
				r.hookStopped = true
				r.hookReason = r.readHookStopReason()
				break loop
			}
			if err := r.writeHostResponse(rep); err != nil {
				switch {
				case r.hookStoppedFlag.Load():
					r.hookStopped = true
					r.hookReason = r.readHookStopReason()
				case r.timedOutFlag.Load():
					r.timedOut = true
				case r.outerTurnCtx.Err() != nil:
					r.outerCanceled = true
				default:
					r.pipeErr = err
				}
				break loop
			}

		case reason := <-r.hookStopCh:
			r.hookStopped = true
			r.hookReason = reason
			break loop

		case <-r.timeoutCh:
			r.timedOut = true
			break loop

		case <-r.outerTurnCtx.Done():
			r.outerCanceled = true
			break loop
		}
	}
}

func (r *cellRun) settleCell() []string {
	// Settlement fence: immediately cancel all in-flight host calls and close
	// the loop signal so host-call goroutines cannot block on replyCh.
	cancelledInFlight := r.snapshotInFlightLabels()
	close(r.loopDone)
	r.timer.Stop()
	r.cellCancel()

	// If the worker has not yet sent cell_done (timeout, cancel, or hookStop),
	// send cancel_cell and drain up to CancelDrainTimeout; discard the worker on
	// any timeout/cancel/hookStop so partial mutations to pre-existing workspace
	// keys can never leak into a later cell.
	r.res.DiscardWorker = r.timedOut || r.outerCanceled || r.hookStopped
	var cancelWriteDone chan struct{}
	if !r.gotCellDone && r.pipeErr == nil {
		reason := "canceled"
		if r.timedOut {
			reason = "timeout"
		} else if r.hookStopped {
			reason = "hook_stopped"
		}
		if cancelFrame, err := codemodewire.NewFrame(codemodewire.FrameCancelCell, r.epoch, r.cellGen, r.evalReqID, codemodewire.CancelCellPayload{Reason: reason}); err == nil {
			cancelWriteDone = make(chan struct{})
			go func() {
				defer close(cancelWriteDone)
				_ = r.req.Lease.WriteFrame(cancelFrame)
			}()
		}
		drainTimer := r.clk.NewTimer(r.limits.CancelDrainTimeout)
	drain:
		for {
			select {
			case fr := <-r.frameCh:
				if fr.err != nil {
					r.res.DiscardWorker = true
					break drain
				}
				if fr.frame.Type == codemodewire.FrameCellDone && fr.frame.WorkerEpoch == r.epoch && fr.frame.CellGen == r.cellGen {
					_ = codemodewire.DecodePayload(fr.frame, &r.donePayload)
					r.gotCellDone = true
					break drain
				}
			case <-drainTimer.C():
				r.res.DiscardWorker = true
				break drain
			}
		}
		drainTimer.Stop()
	}

	// Stop accepting frames from the reader goroutine before discarding so a
	// full frameCh can never deadlock the reader during teardown.
	close(r.stopRead)

	if r.pipeErr != nil || r.req.Lease.RSSKilled() || !r.gotCellDone {
		r.res.DiscardWorker = true
	}

	// Unblock reader goroutine (stdout) and any blocked cancel_cell write (stdin)
	// by discarding the worker before joining.
	if r.res.DiscardWorker {
		r.req.Lease.Discard()
	}

	// Join every goroutine before returning.
	if cancelWriteDone != nil {
		<-cancelWriteDone
	}
	r.closeAllBlobStreams(context.Canceled)
	r.hostCallWG.Wait()
	<-r.readerDone
	if !r.hookStopped && r.hookStoppedFlag.Load() {
		r.hookStopped = true
		r.hookReason = r.readHookStopReason()
		if !r.res.DiscardWorker {
			r.res.DiscardWorker = true
			r.req.Lease.Discard()
		}
	}
	return cancelledInFlight
}

func (r *cellRun) applyOutcome(cancelledInFlight []string) {
	durMS := max(r.clk.Now().Sub(r.startTime).Milliseconds(), 0)
	r.res.DurationMS = durMS
	r.res.HookStopped = r.hookStopped
	r.res.HookStopReason = r.hookReason

	r.res.Evidence.Phases, r.res.Evidence.OmittedCalls = r.snapshotPhases()
	r.stateMu.Lock()
	r.res.ForwardedMedia = r.chosenMedia
	r.res.SettledJobs = slices.Clone(r.settledJobs)
	r.res.LaunchedHandles = slices.Clone(r.launchedHandles)
	r.res.Evidence.ToolCalls = slices.Clone(r.toolCalls)
	r.res.Evidence.LLMCalls = slices.Clone(r.llmCalls)
	r.res.Evidence.AgentCalls = slices.Clone(r.agentCalls)
	r.stateMu.Unlock()

	finalTimeoutMS := int(r.effectiveTimeoutMS.Load())
	switch {
	case r.timedOut:
		r.res.OK = false
		r.res.Status = "timeout"
		r.res.ErrorCode = "timeout"
		r.res.ErrorMessage = fmt.Sprintf("code cell timed out after %d ms", finalTimeoutMS)
	case r.outerCanceled:
		r.res.OK = false
		r.res.Status = "canceled"
		r.res.ErrorCode = "canceled"
		if err := r.outerTurnCtx.Err(); err != nil {
			r.res.ErrorMessage = err.Error()
		} else {
			r.res.ErrorMessage = "code cell canceled"
		}
	case r.hookStopped:
		r.res.OK = false
		r.res.Status = "canceled"
		r.res.ErrorCode = "hook_stopped"
		if r.hookReason != "" {
			r.res.ErrorMessage = r.hookReason
		} else {
			r.res.ErrorMessage = "post-tool hook requested stop"
		}
	case r.pipeErr != nil:
		r.res.OK = false
		r.res.Status = "error"
		r.res.ErrorCode = classifyLeaseError(r.pipeErr)
		r.res.ErrorMessage = r.pipeErr.Error()
		if stderrTail := strings.TrimSpace(r.req.Lease.StderrTail()); stderrTail != "" {
			r.res.ErrorMessage += "\nworker stderr:\n" + stderrTail
		}
	case !r.donePayload.OK:
		r.res.OK = false
		r.res.Status = "error"
		r.res.ErrorCode = r.donePayload.ErrorCode
		if r.res.ErrorCode == "" {
			r.res.ErrorCode = codemodewire.ErrCodeRuntime
		}
		r.res.ErrorMessage = r.donePayload.Error
		if r.res.ErrorMessage == "" {
			r.res.ErrorMessage = "code cell failed"
		}
	default:
		r.res.OK = true
		r.res.Status = "completed"
	}

	if !r.res.OK {
		r.res.ErrorMessage = FormatCellError(CellErrorContext{
			Code:              r.req.Code,
			ErrorCode:         r.res.ErrorCode,
			ErrorMessage:      r.res.ErrorMessage,
			TimeoutMS:         finalTimeoutMS,
			CancelledInFlight: cancelledInFlight,
		})
	}
}

func (r *cellRun) stageWorkspaceCheckpoint() string {
	// Stage immutable workspace generation on clean success.
	var checkpointWarning string
	if r.res.OK && r.req.Workspace != nil && len(r.donePayload.WorkspaceSnapshot) > 0 {
		if r.blobUploadErr != nil {
			checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", r.blobUploadErr)
		} else {
			var hashes []string
			missingBlob := false
			for _, workerID := range r.donePayload.BlobIDs {
				hash, ok := r.completedBlobs[workerID]
				if !ok {
					missingBlob = true
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: missing uploaded blob %q]", workerID)
					break
				}
				hashes = append(hashes, hash)
			}
			if !missingBlob {
				rewritten, err := rewriteSnapshotBlobIDs(r.donePayload.WorkspaceSnapshot, r.completedBlobs)
				if err != nil {
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", err)
				} else if genID, err := r.req.Workspace.StageGeneration(rewritten, hashes); err != nil {
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", err)
				} else {
					r.res.WorkspaceGenID = genID
				}
			}
		}
	} else if r.donePayload.CheckpointError != "" {
		checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %s]", r.donePayload.CheckpointError)
	}
	if r.res.WorkspaceGenID == "" && r.req.Workspace != nil && len(r.newlyPublishedBlobs) > 0 {
		r.req.Workspace.cleanupUnstagedBlobs(r.newlyPublishedBlobs)
	}
	return checkpointWarning
}

func (r *cellRun) finishOutput(checkpointWarning string) {
	rawOutput, wasCapped := buildRawCellOutput(r.outputBuf.String(), r.donePayload, r.res, r.outputCapped, checkpointWarning, r.limits.MaxUncompressedOutputBytes)
	r.res.OutputCappedAtIngress = wasCapped
	r.res.FullOutput = rawOutput

	manifestText := FormatWorkspaceManifest(r.donePayload.Manifest, ManifestMaxChars)
	r.res.WorkspaceManifest = manifestText

	maxChars := r.maxOutputTokens * 4
	if r.req.OutputLimit.MaxChars > 0 && r.req.OutputLimit.MaxChars < maxChars {
		maxChars = r.req.OutputLimit.MaxChars
	}
	projected, retainedRef, retentionFailed, truncatedBy := projectCellOutput(rawOutput, maxChars, r.req.OutputLimit, manifestText, r.req.Host.RetainArtifact)
	r.res.RetainedArtifactRef = retainedRef
	r.res.RetentionFailed = retentionFailed
	r.res.Truncated = truncatedBy != "" || wasCapped
	if truncatedBy != "" {
		r.res.TruncatedBy = truncatedBy
	} else if wasCapped {
		r.res.TruncatedBy = tool.TruncatedByChars
	}
	r.res.Output = projected

	r.res.Evidence.DurationMS = r.res.DurationMS
	r.res.Evidence.Status = r.res.Status
	r.res.Evidence.WorkspaceGenID = r.res.WorkspaceGenID
	r.res.Evidence.WorkspaceManifest = manifestText
}

func (r *cellRun) recordPhase(phase string, tsMS int64) {
	rec := schema.CodePhaseRecord{
		Phase:       clampPhaseLabel(phase),
		TimestampMS: tsMS,
	}
	r.stateMu.Lock()
	if len(r.phaseRing) < maxRecordedPhases {
		r.phaseRing = append(r.phaseRing, rec)
	} else {
		r.phaseRing[r.phaseHead] = rec
		r.phaseHead = (r.phaseHead + 1) % maxRecordedPhases
		r.omittedPhases++
	}
	r.stateMu.Unlock()
}

func (r *cellRun) snapshotPhases() ([]schema.CodePhaseRecord, int) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if len(r.phaseRing) == 0 {
		return nil, r.omittedPhases
	}
	out := make([]schema.CodePhaseRecord, 0, len(r.phaseRing))
	if r.phaseHead == 0 {
		out = append(out, r.phaseRing...)
	} else {
		out = append(out, r.phaseRing[r.phaseHead:]...)
		out = append(out, r.phaseRing[:r.phaseHead]...)
	}
	return out, r.omittedPhases
}

func (r *cellRun) trackInFlight(reqID, label string) func() {
	r.stateMu.Lock()
	r.inFlightLabels[reqID] = label
	r.stateMu.Unlock()
	return func() {
		r.stateMu.Lock()
		delete(r.inFlightLabels, reqID)
		r.stateMu.Unlock()
	}
}

// trackAgentWaitCall counts agent_run and agent_wait host calls: both pause
// the cell timer while waiting on a child delegate that may itself need a
// CPU permit from the shared worker pool.
func (r *cellRun) trackAgentWaitCall(reqID, label string) func() {
	r.agentWaitCalls.Add(1)
	untrack := r.trackInFlight(reqID, label)
	return func() {
		untrack()
		r.agentWaitCalls.Add(-1)
	}
}

func (r *cellRun) snapshotInFlightLabels() []string {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	out := make([]string, 0, len(r.inFlightLabels))
	for _, label := range r.inFlightLabels {
		out = append(out, label)
	}
	return out
}

func (r *cellRun) closeAllBlobStreams(abortErr error) {
	for _, bs := range r.blobStreams {
		if !bs.closed {
			bs.closed = true
			_ = bs.pw.CloseWithError(abortErr)
		}
	}
	r.blobWG.Wait()
	// Drain any upload goroutines that finished publishing before abort so
	// orphaned blobs from aborted cells are still cleaned up.
	for _, bs := range r.blobStreams {
		select {
		case upload := <-bs.done:
			if upload.err == nil && upload.created && upload.hash != "" {
				r.newlyPublishedBlobs = append(r.newlyPublishedBlobs, upload.hash)
			}
		default:
		}
	}
}

func (r *cellRun) sendHostReply(rep hostReply) {
	if r.hookStoppedFlag.Load() {
		return
	}
	select {
	case r.replyCh <- rep:
	case <-r.cellCtx.Done():
	case <-r.loopDone:
	}
}

func (r *cellRun) sendReply(reqID string, payload codemodewire.HostResponsePayload) {
	r.sendHostReply(hostReply{reqID: reqID, payload: payload})
}

func (r *cellRun) sendToolReply(reqID, toolName, artifactRef string, payload codemodewire.HostResponsePayload) {
	r.sendHostReply(hostReply{reqID: reqID, toolName: toolName, artifactRef: artifactRef, payload: payload})
}

func (r *cellRun) writeHostResponse(rep hostReply) error {
	if !r.req.Lease.HasCPUPermit() {
		if err := r.req.Lease.AcquireCPUPermit(r.reacquireCtx); err != nil {
			return err
		}
	}
	frame, err := codemodewire.NewFrame(codemodewire.FrameHostResponse, r.epoch, r.cellGen, rep.reqID, rep.payload)
	if err != nil {
		return err
	}
	err = r.req.Lease.WriteFrame(frame)
	if errors.Is(err, codemodewire.ErrFrameTooLarge) {
		msg := fmt.Sprintf("host response exceeded wire frame limit (%d bytes)", codemodewire.MaxFrameBytes)
		if rep.artifactRef != "" {
			msg += fmt.Sprintf("; inspect retained output via artifacts.read(%q) or artifacts.search(%q, pattern)", rep.artifactRef, rep.artifactRef)
		}
		fallback := toolErrorResponse(rep.toolName, "response_too_large", msg, nil, rep.artifactRef)
		frame, err = codemodewire.NewFrame(codemodewire.FrameHostResponse, r.epoch, r.cellGen, rep.reqID, fallback)
		if err != nil {
			return err
		}
		return r.req.Lease.WriteFrame(frame)
	}
	return err
}

func (r *cellRun) handleBlobChunk(ch codemodewire.BlobChunkPayload) {
	if r.blobUploadErr != nil || r.req.Workspace == nil {
		return
	}
	if ch.BlobID == "" {
		r.blobUploadErr = errors.New("codemode: empty blob_id in blob_chunk")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
	if err != nil {
		r.blobUploadErr = fmt.Errorf("decode blob %q chunk %d: %w", ch.BlobID, ch.Seq, err)
		return
	}
	r.totalBlobBytes += int64(len(raw))
	if r.totalBlobBytes > r.req.Workspace.effectiveSessionQuota() {
		r.blobUploadErr = ErrBlobQuotaExceeded
		return
	}
	bs, ok := r.blobStreams[ch.BlobID]
	if !ok {
		if ch.Seq != 0 {
			r.blobUploadErr = fmt.Errorf("out-of-order blob %q chunk seq %d", ch.BlobID, ch.Seq)
			return
		}
		pr, pw := io.Pipe()
		done := make(chan blobUploadResult, 1)
		bs = &inboundBlobStream{pw: pw, done: done}
		r.blobStreams[ch.BlobID] = bs
		r.blobWG.Go(func() {
			hash, written, created, putErr := r.req.Workspace.putBlobStreamTracked(pr, MaxBlobBytes)
			_ = pr.Close()
			done <- blobUploadResult{hash: hash, bytes: written, created: created, err: putErr}
		})
	}
	if ch.Seq != bs.nextSeq {
		r.blobUploadErr = fmt.Errorf("out-of-order blob %q chunk seq %d want %d", ch.BlobID, ch.Seq, bs.nextSeq)
		return
	}
	bs.nextSeq++
	if len(raw) > 0 {
		if _, err := bs.pw.Write(raw); err != nil {
			r.blobUploadErr = err
			return
		}
	}
	if ch.EOF {
		bs.closed = true
		_ = bs.pw.Close()
		upload := <-bs.done
		if upload.err != nil {
			r.blobUploadErr = upload.err
			return
		}
		r.completedBlobs[ch.BlobID] = upload.hash
		if upload.created {
			r.newlyPublishedBlobs = append(r.newlyPublishedBlobs, upload.hash)
		}
	}
}

func (r *cellRun) dispatchHostCall(frame codemodewire.Frame) {
	var hc codemodewire.HostCallPayload
	if err := codemodewire.DecodePayload(frame, &hc); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID: frame.ReqID,
			payload: codemodewire.HostResponsePayload{
				OK:    false,
				Error: &codemodewire.HostError{Name: "HostError", Code: "bad_request", Message: err.Error()},
			},
		})
		return
	}

	if r.handleControlHostCall(frame, hc) {
		return
	}

	// Enforce max_outstanding_host_calls BEFORE spawning any async goroutine.
	if r.inFlight >= r.limits.MaxOutstandingHostCalls {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: limitErrorResponse("max_outstanding_host_calls", fmt.Sprintf("max outstanding host calls (%d) exceeded", r.limits.MaxOutstandingHostCalls)),
		})
		return
	}

	// Fence any new nested call once a PostToolUse hook has requested stop.
	if r.hookStoppedFlag.Load() {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse(hc.Method, "hook_stopped", "nested call fenced after post-tool hook requested stop", nil, ""),
		})
		return
	}

	switch hc.Method {
	case "tool":
		r.handleToolHostCall(frame, hc)
	case "artifact":
		r.handleArtifactHostCall(frame, hc)
	case "llm_query":
		r.handleLLMQueryHostCall(frame, hc)
	case "agent_run", "agent_spawn", "agent_send":
		r.handleAgentRunHostCall(frame, hc)
	case "agent_wait":
		r.handleAgentWaitHostCall(frame, hc)
	case "agent_stop":
		r.handleAgentStopHostCall(frame, hc)
	case "sleep":
		r.handleSleepHostCall(frame, hc)
	case codemodewire.MethodFS:
		r.handleFSHostCall(frame, hc)
	default:
		_ = r.writeHostResponse(hostReply{
			reqID: frame.ReqID,
			payload: codemodewire.HostResponsePayload{
				OK:    false,
				Error: &codemodewire.HostError{Name: "HostError", Code: "unknown_method", Message: fmt.Sprintf("unknown host method %q", hc.Method)},
			},
		})
	}
}

func (r *cellRun) handleControlHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) bool {
	// Synchronous, non-blocking metadata/control methods execute immediately
	// without consuming an in-flight goroutine slot.
	switch hc.Method {
	case "tools_list":
		items := []CatalogListItem{}
		if r.req.Catalog != nil {
			items = r.req.Catalog.List()
		}
		_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(items)})
		return true
	case "tools_search":
		var args struct {
			Query     string `json:"query"`
			Limit     int    `json:"limit"`
			Namespace string `json:"namespace"`
		}
		_ = json.Unmarshal(hc.Args, &args)
		items := []CatalogListItem{}
		if r.req.Catalog != nil {
			items = r.req.Catalog.Search(args.Query, args.Limit, args.Namespace)
		}
		_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(items)})
		return true
	case "tools_describe":
		var args struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(hc.Args, &args)
		if r.req.Catalog == nil {
			_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: toolErrorResponse(args.Name, "not_found", ErrToolNotFound.Error(), nil, "")})
			return true
		}
		dts, err := r.req.Catalog.Describe(args.Name)
		if err != nil {
			_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: toolErrorResponse(args.Name, "not_found", err.Error(), nil, "")})
			return true
		}
		_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(dts)})
		return true
	case "phase":
		var args struct {
			Phase string `json:"phase"`
		}
		_ = json.Unmarshal(hc.Args, &args)
		tsMS := r.clk.Now().UnixMilli()
		r.recordPhase(args.Phase, tsMS)
		r.req.Host.OnPhase(args.Phase, tsMS)
		_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"phase": args.Phase})})
		return true
	case "log":
		var args struct {
			Message string `json:"message"`
			Phase   string `json:"phase"`
		}
		_ = json.Unmarshal(hc.Args, &args)
		r.req.Host.OnLog(args.Message, args.Phase)
		_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(true)})
		return true
	case "image":
		var args struct {
			MediaRef string `json:"mediaRef"` //nolint:tagliatelle // JS image(mediaRef) API contract is camelCase
		}
		_ = json.Unmarshal(hc.Args, &args)
		r.stateMu.Lock()
		if r.chosenMedia != nil {
			r.stateMu.Unlock()
			_ = r.writeHostResponse(hostReply{
				reqID:   frame.ReqID,
				payload: limitErrorResponse("image_limit", "at most 1 image or PDF attachment may be forwarded per run_code cell"),
			})
			return true
		}
		media, ok := r.mediaHandles[args.MediaRef]
		if !ok || media == nil {
			r.stateMu.Unlock()
			_ = r.writeHostResponse(hostReply{
				reqID:   frame.ReqID,
				payload: toolErrorResponse("image", "not_found", fmt.Sprintf("unknown mediaRef %q (mediaRef handles are scoped to the run_code cell that called tools.read_file; call tools.read_file and await globalThis.image(r) in the same cell)", args.MediaRef), nil, ""),
			})
			return true
		}
		r.chosenMedia = media
		r.stateMu.Unlock()
		_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"attached": true, "mediaRef": args.MediaRef})})
		return true
	}
	return false
}

func (r *cellRun) handleToolHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	if r.nestedToolCount >= r.limits.MaxNestedToolCalls {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: limitErrorResponse("max_nested_tool_calls", fmt.Sprintf("max nested tool calls (%d) exceeded", r.limits.MaxNestedToolCalls)),
		})
		return
	}
	var args struct {
		Name  string          `json:"name"`
		Args  json.RawMessage `json:"args"`
		Phase string          `json:"phase"`
	}
	if err := json.Unmarshal(hc.Args, &args); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("", "validation", err.Error(), nil, ""),
		})
		return
	}
	canonical := args.Name
	resolvedInCatalog := false
	if r.req.Catalog != nil {
		if entry, ok := r.req.Catalog.Resolve(args.Name); ok {
			canonical = entry.CanonicalName
			resolvedInCatalog = true
		}
	}
	var orderTicket *NestedCallTicket
	if enqueuer, ok := r.req.Host.(ToolOrderEnqueuer); ok {
		orderTicket = enqueuer.EnqueueTool(canonical)
	}
	r.nestedToolCount++
	r.inFlight++
	extendTimeout := func(minRemaining time.Duration) {
		if r.req.TimeoutMS > 0 || minRemaining <= 0 {
			return
		}
		elapsed := max(r.clk.Now().Sub(r.startTime), 0)
		maxRemaining := max(time.Duration(r.limits.MaxTimeoutMS)*time.Millisecond-elapsed, 0)
		if extended, newRem := r.timer.ExtendToAtLeast(minRemaining, maxRemaining); extended {
			newTotal := min(int64((elapsed+newRem)/time.Millisecond), int64(r.limits.MaxTimeoutMS))
			for {
				cur := r.effectiveTimeoutMS.Load()
				if newTotal <= cur || r.effectiveTimeoutMS.CompareAndSwap(cur, newTotal) {
					break
				}
			}
		}
	}
	r.hostCallWG.Go(func() {
		untrack := r.trackInFlight(frame.ReqID, "tool:"+canonical)
		defer untrack()
		// Hold a call's FIFO order ticket until its reply is queued, not merely
		// until the host call returns: otherwise the next ordered call can execute
		// and enqueue its reply ahead of this one.
		defer orderTicket.Release()
		out := r.req.Host.ExecTool(r.cellCtx, BridgeToolRequest{
			CallID:        frame.ReqID,
			Name:          canonical,
			Args:          args.Args,
			Phase:         args.Phase,
			OrderTicket:   orderTicket,
			PauseTimer:    r.timer.Pause,
			ExtendTimeout: extendTimeout,
			OnHookStop:    r.notifyHookStop,
		})
		if out.HookStopped {
			r.notifyHookStop(out.HookStopReason)
		}
		r.stateMu.Lock()
		if out.Record.Tool != "" {
			r.toolCalls = append(r.toolCalls, out.Record)
		}
		if out.SettledJob != nil && out.SettledJob.JobID != "" {
			r.settledJobs = append(r.settledJobs, *out.SettledJob)
		}
		if out.LaunchedHandle != "" {
			r.launchedHandles = append(r.launchedHandles, out.LaunchedHandle)
		}
		var mediaDesc map[string]any
		if out.OK && out.Media != nil && len(out.Media.Data) > 0 {
			ref := fmt.Sprintf("media_%d_%d", r.cellGen, r.mediaSeq.Add(1))
			r.mediaHandles[ref] = out.Media
			kind := "image"
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(out.Media.MediaType)), "application/pdf") {
				kind = "pdf"
			}
			textSummary := ""
			if m, ok := out.Value.(map[string]any); ok {
				textSummary, _ = m["text"].(string)
			}
			mediaDesc = map[string]any{
				"kind":      kind,
				"mediaRef":  ref,
				"mediaType": out.Media.MediaType,
				"bytes":     len(out.Media.Data),
				"text":      textSummary,
			}
		}
		r.stateMu.Unlock()

		if !out.OK {
			errMsg := out.ErrorMessage
			structuredErr := out.StructuredError
			if !resolvedInCatalog && out.ErrorCode == "rejected" && r.req.Catalog != nil {
				var suggestions []string
				errMsg, suggestions = EnrichUnknownToolError(r.req.Catalog, args.Name, errMsg)
				if len(suggestions) > 0 && structuredErr == nil {
					structuredErr = map[string]any{"suggestions": suggestions}
				}
			} else if out.ErrorCode == "validation" && r.req.Catalog != nil {
				var dts string
				lookupName := canonical
				if !resolvedInCatalog && out.Record.Tool != "" {
					lookupName = out.Record.Tool
				}
				errMsg, dts = EnrichValidationToolError(r.req.Catalog, lookupName, errMsg)
				if dts != "" && structuredErr == nil {
					structuredErr = map[string]any{"signature": dts}
				}
			}
			r.sendToolReply(frame.ReqID, args.Name, out.ArtifactRef, toolErrorResponse(args.Name, out.ErrorCode, errMsg, structuredErr, out.ArtifactRef))
			return
		}
		if mediaDesc != nil {
			r.sendToolReply(frame.ReqID, args.Name, out.ArtifactRef, okJSONResponse(mediaDesc))
			return
		}
		val := out.Value
		if out.BreakerHint != "" {
			if m, ok := val.(map[string]any); ok {
				cloned := maps.Clone(m)
				cloned["breakerHint"] = out.BreakerHint
				val = cloned
			}
		}
		r.sendToolReply(frame.ReqID, args.Name, out.ArtifactRef, okJSONResponse(val))
	})
}

func (r *cellRun) handleArtifactHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	if r.nestedToolCount >= r.limits.MaxNestedToolCalls {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: limitErrorResponse("max_nested_tool_calls", fmt.Sprintf("max nested tool calls (%d) exceeded", r.limits.MaxNestedToolCalls)),
		})
		return
	}
	raw, err := decodeArtifactArgs(hc.Args)
	if err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("read_transcript", "validation", err.Error()+" (artifacts.* options use camelCase: offsetBytes, maxBytes, startLine, count, limit, ignoreCase, contextLines)", nil, ""),
		})
		return
	}
	var orderTicket *NestedCallTicket
	if enqueuer, ok := r.req.Host.(ToolOrderEnqueuer); ok {
		orderTicket = enqueuer.EnqueueTool("read_transcript")
	}
	r.nestedToolCount++
	r.inFlight++
	r.hostCallWG.Go(func() {
		untrack := r.trackInFlight(frame.ReqID, "artifact:"+raw.Op)
		defer untrack()
		// Hold a call's FIFO order ticket until its reply is queued, not merely
		// until the host call returns: otherwise the next ordered call can execute
		// and enqueue its reply ahead of this one.
		defer orderTicket.Release()
		artStart := r.clk.Now()
		var offsetBytes int64
		if raw.OffsetBytes != nil {
			offsetBytes = *raw.OffsetBytes
		}
		val, err := r.req.Host.ArtifactOp(r.cellCtx, BridgeArtifactRequest{
			CallID:       frame.ReqID,
			Op:           raw.Op,
			Ref:          raw.Ref,
			OffsetBytes:  offsetBytes,
			OffsetSet:    raw.OffsetBytes != nil,
			MaxBytes:     raw.MaxBytes,
			StartLine:    raw.StartLine,
			Count:        raw.Count,
			Pattern:      raw.Pattern,
			Limit:        raw.Limit,
			IgnoreCase:   raw.IgnoreCase,
			ContextLines: raw.ContextLines,
			Phase:        raw.Phase,
			OrderTicket:  orderTicket,
			OnHookStop:   r.notifyHookStop,
		})
		durMS := max(r.clk.Now().Sub(artStart).Milliseconds(), 0)
		rec := schema.CodeToolCallRecord{
			CallID:     frame.ReqID,
			Tool:       "read_transcript",
			Phase:      raw.Phase,
			OK:         err == nil,
			DurationMS: durMS,
		}
		errCode := ""
		if err != nil {
			errCode = "tool_error"
			if te, ok := errors.AsType[*ArtifactHostError](err); ok && te.Code != "" {
				errCode = te.Code
			}
			rec.ErrorCode = errCode
		}
		r.stateMu.Lock()
		r.toolCalls = append(r.toolCalls, rec)
		r.stateMu.Unlock()
		if err != nil {
			r.sendReply(frame.ReqID, toolErrorResponse("read_transcript", errCode, err.Error(), nil, ""))
			return
		}
		r.sendReply(frame.ReqID, okJSONResponse(val))
	})
}

func (r *cellRun) handleLLMQueryHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	if r.llmQueryCount >= r.limits.MaxLLMQueries {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: limitErrorResponse("max_llm_queries", fmt.Sprintf("max llm queries (%d) exceeded for cell", r.limits.MaxLLMQueries)),
		})
		return
	}
	var raw struct {
		Prompt          string         `json:"prompt"`
		System          string         `json:"system"`
		Model           string         `json:"model"`
		ReasoningEffort string         `json:"reasoning_effort"`
		Schema          map[string]any `json:"schema"`
		MaxTokens       int            `json:"max_tokens"`
		Repair          *bool          `json:"repair"`
		Intent          string         `json:"intent"`
		Phase           string         `json:"phase"`
	}
	if err := json.Unmarshal(hc.Args, &raw); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("llm.query", "validation", err.Error(), nil, ""),
		})
		return
	}
	if utf8.RuneCountInString(raw.Prompt) > r.limits.MaxLLMPromptChars {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: limitErrorResponse("max_llm_prompt_chars", fmt.Sprintf("llm.query prompt exceeds %d characters", r.limits.MaxLLMPromptChars)),
		})
		return
	}
	r.llmQueryCount++
	r.inFlight++
	r.hostCallWG.Go(func() {
		untrack := r.trackInFlight(frame.ReqID, "llm.query")
		defer untrack()
		select {
		case r.llmSem <- struct{}{}:
			defer func() { <-r.llmSem }()
		case <-r.cellCtx.Done():
			r.sendReply(frame.ReqID, toolErrorResponse("llm.query", "canceled", r.cellCtx.Err().Error(), nil, ""))
			return
		}
		qid := fmt.Sprintf("q_%s_%d", r.req.CellID, r.querySeq.Add(1))
		qRes := r.req.Host.LLMQuery(r.cellCtx, BridgeLLMRequest{
			QueryID:         qid,
			Prompt:          raw.Prompt,
			System:          raw.System,
			Model:           raw.Model,
			ReasoningEffort: raw.ReasoningEffort,
			Schema:          raw.Schema,
			MaxTokens:       raw.MaxTokens,
			Repair:          raw.Repair,
			Intent:          raw.Intent,
			Phase:           raw.Phase,
		})
		rec := buildCodeLLMRecord(qid, raw.Intent, raw.Phase, qRes)
		r.stateMu.Lock()
		r.llmCalls = append(r.llmCalls, rec)
		r.stateMu.Unlock()

		if qRes.Err != nil {
			r.sendReply(frame.ReqID, classifyLLMErrorResponse(qRes.Err, qRes.Text))
			return
		}
		if raw.Schema != nil || qRes.HasSchema {
			r.sendReply(frame.ReqID, okJSONResponse(qRes.Data))
			return
		}
		r.sendReply(frame.ReqID, okJSONResponse(qRes.Text))
	})
}

func (r *cellRun) handleAgentRunHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	isSpawn := hc.Method == "agent_spawn"
	isSend := hc.Method == "agent_send"
	opName := "agents.run"
	if isSpawn {
		opName = "agents.spawn"
	} else if isSend {
		opName = "agents.send"
	}
	if r.agentRunCount >= r.limits.MaxAgentRuns {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: limitErrorResponse("max_agent_runs", fmt.Sprintf("max agent runs (%d) exceeded for cell", r.limits.MaxAgentRuns)),
		})
		return
	}
	var (
		agentReq BridgeAgentRunRequest
		sendReq  BridgeAgentSendRequest
	)
	if isSend {
		if err := json.Unmarshal(hc.Args, &sendReq); err != nil {
			_ = r.writeHostResponse(hostReply{
				reqID:   frame.ReqID,
				payload: toolErrorResponse(opName, "validation", err.Error(), nil, ""),
			})
			return
		}
		if strings.TrimSpace(sendReq.DelegateID) == "" || strings.TrimSpace(sendReq.Message) == "" {
			_ = r.writeHostResponse(hostReply{
				reqID:   frame.ReqID,
				payload: toolErrorResponse(opName, "validation", "delegate_id and message are required", nil, ""),
			})
			return
		}
	} else if err := json.Unmarshal(hc.Args, &agentReq); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse(opName, "validation", err.Error(), nil, ""),
		})
		return
	}
	r.agentRunCount++
	r.inFlight++
	var untrack func()
	if isSpawn {
		untrack = r.trackInFlight(frame.ReqID, opName)
	} else {
		untrack = r.trackAgentWaitCall(frame.ReqID, opName)
	}
	r.hostCallWG.Go(func() {
		defer untrack()
		select {
		case r.agentSem <- struct{}{}:
			defer func() { <-r.agentSem }()
		case <-r.cellCtx.Done():
			r.sendReply(frame.ReqID, toolErrorResponse(opName, "canceled", r.cellCtx.Err().Error(), nil, ""))
			return
		}
		if isSpawn {
			agentReq.OnHookStop = r.notifyHookStop
			// The synchronous spawn wait covers the child's first
			// turn and its PostToolUse hooks; the cell budget
			// measures the cell's own progress, not host-side wait
			// machinery, so the timer stays paused until the spawn
			// reply is sent.
			r.timer.Pause(true)
			defer r.timer.Pause(false)
			spawned, err := r.req.Host.AgentSpawn(r.cellCtx, agentReq)
			if err != nil {
				if !r.hookStoppedFlag.Load() {
					r.sendReply(frame.ReqID, classifyAgentErrorResponse(opName, err))
				}
				return
			}
			if spawned.ID != "" {
				r.stateMu.Lock()
				r.launchedHandles = append(r.launchedHandles, spawned.ID)
				r.stateMu.Unlock()
			}
			if r.hookStoppedFlag.Load() {
				return
			}
			r.sendReply(frame.ReqID, okJSONResponse(spawned))
			return
		}
		r.timer.Pause(true)
		defer r.timer.Pause(false)
		var (
			aRes BridgeAgentResult
			err  error
		)
		if isSend {
			sendReq.OnHookStop = r.notifyHookStop
			aRes, err = r.req.Host.AgentSend(r.cellCtx, sendReq)
		} else {
			agentReq.OnHookStop = r.notifyHookStop
			aRes, err = r.req.Host.AgentRun(r.cellCtx, agentReq)
		}
		if err != nil {
			if !r.hookStoppedFlag.Load() {
				r.sendReply(frame.ReqID, classifyAgentErrorResponse(opName, err))
			}
			return
		}
		if rec, ok := agentCallRecord(aRes); ok {
			r.stateMu.Lock()
			r.agentCalls = append(r.agentCalls, rec)
			r.stateMu.Unlock()
		}
		if r.hookStoppedFlag.Load() {
			return
		}
		r.sendReply(frame.ReqID, okJSONResponse(aRes))
	})
}

func (r *cellRun) handleAgentWaitHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(hc.Args, &args); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("agents.wait", "validation", err.Error(), nil, ""),
		})
		return
	}
	r.inFlight++
	untrack := r.trackAgentWaitCall(frame.ReqID, "agents.wait")
	r.hostCallWG.Go(func() {
		defer untrack()
		r.timer.Pause(true)
		defer r.timer.Pause(false)
		aRes, err := r.req.Host.AgentWait(r.cellCtx, args.ID)
		if err != nil {
			r.sendReply(frame.ReqID, classifyAgentErrorResponse("agents.wait", err))
			return
		}
		if rec, ok := agentCallRecord(aRes); ok {
			r.stateMu.Lock()
			r.agentCalls = append(r.agentCalls, rec)
			r.stateMu.Unlock()
		}
		r.sendReply(frame.ReqID, okJSONResponse(aRes))
	})
}

func (r *cellRun) handleAgentStopHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(hc.Args, &args); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("agents.stop", "validation", err.Error(), nil, ""),
		})
		return
	}
	r.inFlight++
	untrack := r.trackInFlight(frame.ReqID, "agents.stop")
	r.hostCallWG.Go(func() {
		defer untrack()
		r.timer.Pause(true)
		defer r.timer.Pause(false)
		out, err := r.req.Host.AgentStop(r.cellCtx, args.ID)
		if err != nil {
			r.sendReply(frame.ReqID, classifyAgentErrorResponse("agents.stop", err))
			return
		}
		r.sendReply(frame.ReqID, okJSONResponse(out))
	})
}

func (r *cellRun) handleSleepHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	var args struct {
		MS float64 `json:"ms"`
	}
	if err := json.Unmarshal(hc.Args, &args); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("sleep", "validation", err.Error(), nil, ""),
		})
		return
	}
	if math.IsNaN(args.MS) || math.IsInf(args.MS, 0) || args.MS < 0 || args.MS > MaxSleepMS {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("sleep", "validation", fmt.Sprintf("sleep ms must be between 0 and %d", MaxSleepMS), nil, ""),
		})
		return
	}
	delayMS := int64(args.MS)
	if delayMS == 0 {
		_ = r.writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"slept_ms": 0})})
		return
	}
	r.inFlight++
	r.hostCallWG.Go(func() {
		untrack := r.trackInFlight(frame.ReqID, "sleep")
		defer untrack()
		t := r.clk.NewTimer(time.Duration(delayMS) * time.Millisecond)
		defer t.Stop()
		select {
		case <-t.C():
			r.sendReply(frame.ReqID, okJSONResponse(map[string]any{"slept_ms": delayMS}))
		case <-r.cellCtx.Done():
			r.sendReply(frame.ReqID, toolErrorResponse("sleep", "canceled", r.cellCtx.Err().Error(), nil, ""))
		}
	})
}

func (r *cellRun) handleFSHostCall(frame codemodewire.Frame, hc codemodewire.HostCallPayload) {
	var fsReq codemodewire.FSCallPayload
	if err := json.Unmarshal(hc.Args, &fsReq); err != nil {
		_ = r.writeHostResponse(hostReply{
			reqID:   frame.ReqID,
			payload: toolErrorResponse("fs", "validation", err.Error(), nil, ""),
		})
		return
	}
	var orderTicket *NestedCallTicket
	if fsClass, ok := codemodewire.FSClass(fsReq.Op); ok && fsClass != "" {
		if enqueuer, ok := r.req.Host.(ToolOrderEnqueuer); ok {
			orderTicket = enqueuer.EnqueueTool(fsClass)
		}
	}
	r.inFlight++
	r.hostCallWG.Go(func() {
		untrack := r.trackInFlight(frame.ReqID, "fs:"+fsReq.Op)
		defer untrack()
		// Hold a call's FIFO order ticket until its reply is queued, not merely
		// until the host call returns: otherwise the next ordered call can execute
		// and enqueue its reply ahead of this one.
		defer orderTicket.Release()
		val, err := r.req.Host.FSOp(r.cellCtx, BridgeFSRequest{
			CallID:      frame.ReqID,
			Payload:     fsReq,
			OrderTicket: orderTicket,
			OnHookStop:  r.notifyHookStop,
		})
		if err != nil {
			r.sendReply(frame.ReqID, fsErrorResponse(err))
			return
		}
		r.sendReply(frame.ReqID, okJSONResponse(val))
	})
}

func clampPhaseLabel(phase string) string {
	cut := runetrim.Cut(phase, maxPhaseLabelBytes)
	if len(cut) < len(phase) {
		return strings.Clone(cut)
	}
	return cut
}

func appendBoundedOutput(buf *strings.Builder, current *int64, capped *bool, maxBytes int64, chunk string, continuation bool) {
	if len(chunk) == 0 {
		return
	}
	if buf.Len() > 0 && !continuation {
		if *current+1 <= maxBytes {
			buf.WriteByte('\n')
			*current++
		} else {
			*capped = true
			return
		}
	}
	if *current >= maxBytes {
		*capped = true
		return
	}
	rem := maxBytes - *current
	if int64(len(chunk)) <= rem {
		buf.WriteString(chunk)
		*current += int64(len(chunk))
		return
	}
	trimmed := runetrim.Cut(chunk, int(rem))
	buf.WriteString(trimmed)
	*current += int64(len(trimmed))
	*capped = true
}

const ingressCapMarker = "[cell output capped at 8 MiB ingress limit; excess output dropped]"

func buildRawCellOutput(streamed string, done codemodewire.CellDonePayload, res CellResult, capped bool, checkpointWarning string, maxBytes int64) (string, bool) {
	var tailParts []string
	if res.OK {
		if len(done.Result) > 0 {
			tailParts = append(tailParts, string(done.Result))
		} else if done.ResultText != "" && done.ResultText != "undefined" {
			tailParts = append(tailParts, done.ResultText)
		}
	} else if res.ErrorMessage != "" {
		tailParts = append(tailParts, res.ErrorMessage)
	}
	if !res.OK && len(res.LaunchedHandles) > 0 {
		tailParts = append(tailParts, "[launched_handles] "+strings.Join(res.LaunchedHandles, ", "))
	}
	if checkpointWarning != "" {
		tailParts = append(tailParts, checkpointWarning)
	}

	parts := make([]string, 0, 2+len(tailParts))
	if streamed != "" {
		parts = append(parts, streamed)
	}
	if capped {
		parts = append(parts, ingressCapMarker)
	}
	parts = append(parts, tailParts...)

	totalLen := 0
	for i, p := range parts {
		if i > 0 {
			totalLen++
		}
		totalLen += len(p)
	}
	if maxBytes > 0 && int64(totalLen) > maxBytes {
		trailerParts := make([]string, 0, 1+len(tailParts))
		trailerParts = append(trailerParts, ingressCapMarker)
		trailerParts = append(trailerParts, tailParts...)
		trailerStr := strings.Join(trailerParts, "\n")
		if streamed == "" {
			return runetrim.Cut(trailerStr, int(maxBytes)), true
		}
		trailer := "\n" + trailerStr
		if len(trailer) >= int(maxBytes) {
			return runetrim.Cut(trailerStr, int(maxBytes)), true
		}
		bodyBudget := int(maxBytes) - len(trailer)
		return runetrim.Cut(streamed, bodyBudget) + trailer, true
	}
	return strings.Join(parts, "\n"), capped
}

func appendLine(body, line string) string {
	if line == "" {
		return body
	}
	if body == "" {
		return line
	}
	if strings.HasSuffix(body, "\n") {
		return body + line
	}
	return body + "\n" + line
}

func splitPreviewPieces(source string, strategy schema.TruncationStrategy, previewBudget int) (head, tail string) {
	if previewBudget <= 0 || source == "" {
		return "", ""
	}
	switch strategy {
	case schema.TruncTail:
		tailStart := max(len(source)-previewBudget, 0)
		return "", runetrim.TrimLeadingPartialString(source[tailStart:])
	case schema.TruncHead, schema.TruncHeadCount:
		return runetrim.Cut(source, previewBudget), ""
	default:
		if previewBudget < 2 {
			return runetrim.Cut(source, previewBudget), ""
		}
		headLen := max((previewBudget*6)/10, 1)
		tailLen := previewBudget - headLen
		head = runetrim.Cut(source, headLen)
		tailStart := max(len(source)-tailLen, len(head))
		tail = runetrim.TrimLeadingPartialString(source[tailStart:])
		return head, tail
	}
}

func joinPreview(head, marker, tail string) string {
	switch {
	case head != "" && tail != "":
		return head + "\n" + marker + "\n" + tail
	case head != "":
		return head + "\n" + marker
	case tail != "":
		return marker + "\n" + tail
	default:
		return marker
	}
}

func projectCellOutput(raw string, maxChars int, outLimit schema.ToolOutputLimit, manifestText string, retain func([]byte) (string, error)) (projected, artifactRef string, retentionFailed bool, truncatedBy tool.TruncationReason) {
	if maxChars <= 0 {
		maxChars = DefaultOutputTokens * 4
	}

	needsLineLimit := outLimit.MaxLines > 0 && strings.Count(raw, "\n")+1 > outLimit.MaxLines
	if !needsLineLimit {
		if manifestText != "" {
			sepLen := 0
			if raw != "" && !strings.HasSuffix(raw, "\n") {
				sepLen = 1
			}
			if len(raw)+sepLen+len(manifestText) <= maxChars {
				return appendLine(raw, manifestText), "", false, ""
			}
		}
		if len(raw) <= maxChars && (manifestText == "" || maxChars <= len(manifestText)+160) {
			return raw, "", false, ""
		}
	}

	// Reserve the workspace manifest footer and one mandatory newline separator
	// up front so any body <= bodyLimit guarantees len(projected) <= maxChars.
	footer := ""
	bodyLimit := maxChars
	if manifestText != "" && maxChars > len(manifestText)+160 {
		footer = manifestText
		bodyLimit = maxChars - 1 - len(footer)
	}

	var retentionNote string
	var compactNotice string
	if retain != nil {
		ref, err := retain([]byte(raw))
		if err != nil {
			retentionFailed = true
			retentionNote = fmt.Sprintf("[retention_failed: %v]", err)
			compactNotice = "[truncated; retention_failed]"
		} else if ref != "" {
			artifactRef = ref
			retentionNote = fmt.Sprintf("[full output retained: %s]", ref)
			compactNotice = fmt.Sprintf("[truncated; %s]", ref)
		}
	}
	if compactNotice == "" {
		compactNotice = "[truncated]"
	}

	source := raw
	reason := tool.TruncatedByChars
	if needsLineLimit {
		if cut, lineReason := tool.ApplyOutputLimit(raw, schema.ToolOutputLimit{
			MaxLines: outLimit.MaxLines,
			Strategy: outLimit.Strategy,
		}); lineReason != "" {
			source = cut
			reason = lineReason
		}
		if body := appendLine(source, retentionNote); len(body) <= bodyLimit {
			return appendLine(body, footer), artifactRef, retentionFailed, reason
		}
		if body := appendLine(source, compactNotice); len(body) <= bodyLimit {
			return appendLine(body, footer), artifactRef, retentionFailed, reason
		}
		reason = tool.TruncatedByChars
	}

	sepBytes := 2
	if outLimit.Strategy == schema.TruncTail || outLimit.Strategy == schema.TruncHead || outLimit.Strategy == schema.TruncHeadCount {
		sepBytes = 1
	}

	formatDetailed := func(omitted int) string {
		marker := fmt.Sprintf("... [%d bytes omitted] ...", omitted)
		if retentionNote != "" {
			return marker + "\n" + retentionNote
		}
		return marker
	}
	maxDetailed := formatDetailed(len(source))
	if previewBudget := bodyLimit - len(maxDetailed) - sepBytes; previewBudget >= 24 {
		head, tail := splitPreviewPieces(source, outLimit.Strategy, previewBudget)
		marker := formatDetailed(max(len(source)-len(head)-len(tail), 0))
		return appendLine(joinPreview(head, marker, tail), footer), artifactRef, retentionFailed, reason
	}

	// Space is tight: drop detailed byte counts and use the compact notice (or
	// a bare "[truncated]" if even the inline artifact ref cannot fit; the ref
	// still rides on the tool completion event).
	for _, marker := range []string{compactNotice, "[truncated]"} {
		if previewBudget := bodyLimit - len(marker) - sepBytes; previewBudget >= 2 {
			head, tail := splitPreviewPieces(source, outLimit.Strategy, previewBudget)
			return appendLine(joinPreview(head, marker, tail), footer), artifactRef, retentionFailed, reason
		}
		if len(marker) <= bodyLimit {
			return appendLine(marker, footer), artifactRef, retentionFailed, reason
		}
	}
	return appendLine(runetrim.Cut("[truncated]", bodyLimit), footer), artifactRef, retentionFailed, reason
}

// FormatWorkspaceManifest renders a compact L2 variable manifest footer capped
// at maxChars, marking functions/closures/promises as live-only.
func FormatWorkspaceManifest(entries []codemodewire.ManifestEntry, maxChars int) string {
	if len(entries) == 0 {
		return ""
	}
	if maxChars <= 0 {
		maxChars = ManifestMaxChars
	}
	var b strings.Builder
	b.WriteString("[workspace] ")
	for i, e := range entries {
		var item string
		if e.LiveOnly {
			item = fmt.Sprintf("%s:%s(live-only)", e.Name, e.Type)
		} else if e.Preview != "" {
			prev := e.Preview
			if len(prev) > 40 {
				prev = runetrim.Cut(prev, 40) + "..."
			}
			item = fmt.Sprintf("%s:%s=%s", e.Name, e.Type, prev)
		} else {
			item = fmt.Sprintf("%s:%s", e.Name, e.Type)
		}
		sep := ""
		if i > 0 {
			sep = ", "
		}
		if b.Len()+len(sep)+len(item) > maxChars-16 {
			fmt.Fprintf(&b, ", +%d more", len(entries)-i)
			break
		}
		b.WriteString(sep)
		b.WriteString(item)
	}
	return b.String()
}

func okJSONResponse(val any) codemodewire.HostResponsePayload {
	if raw, ok := val.(json.RawMessage); ok && len(raw) > 0 {
		return codemodewire.HostResponsePayload{OK: true, Result: raw}
	}
	// The cell decodes with JSON.parse, so '<'/'>'/'&' stay raw: escaping each
	// to a six-byte \u00XX form multiplies markup-heavy results past the frame
	// cap the raw bytes fit.
	raw, err := codemodewire.MarshalNoEscapeHTML(val)
	if err != nil {
		return codemodewire.HostResponsePayload{
			OK:    false,
			Error: &codemodewire.HostError{Name: "HostError", Code: "marshal_error", Message: err.Error()},
		}
	}
	return codemodewire.HostResponsePayload{OK: true, Result: raw}
}

// fsErrorResponse maps an FSOp failure onto the wire as a Node-shaped error
// so bootstrap.js rebuilds it with its errno on err.code.
func fsErrorResponse(err error) codemodewire.HostResponsePayload {
	if fsErr, ok := errors.AsType[*FSHostError](err); ok {
		return codemodewire.HostResponsePayload{
			OK:    false,
			Error: &codemodewire.HostError{Name: "Error", Code: fsErr.Code, Message: fsErr.Message},
		}
	}
	return toolErrorResponse("fs", "io_error", err.Error(), nil, "")
}

func toolErrorResponse(toolName, code, msg string, structured any, artifactRef string) codemodewire.HostResponsePayload {
	if code == "" {
		code = "tool_error"
	}
	env := map[string]any{
		"__evener_tool_error__": true,
		"tool":                  toolName,
	}
	if structured != nil {
		env["structuredContent"] = structured
	}
	if artifactRef != "" {
		env["artifactRef"] = artifactRef
	}
	raw, _ := json.Marshal(env)
	return codemodewire.HostResponsePayload{
		OK: false,
		Error: &codemodewire.HostError{
			Name:              "ToolError",
			Code:              code,
			Message:           msg,
			StructuredContent: raw,
		},
	}
}

func limitErrorResponse(code, msg string) codemodewire.HostResponsePayload {
	return codemodewire.HostResponsePayload{
		OK: false,
		Error: &codemodewire.HostError{
			Name:    "LimitError",
			Code:    code,
			Message: msg,
		},
	}
}

func agentCallRecord(aRes BridgeAgentResult) (schema.CodeAgentCallRecord, bool) {
	if aRes.Record == nil {
		return schema.CodeAgentCallRecord{}, false
	}
	return *aRes.Record, true
}

func classifyCommonCallError(err error, rawReply string) (codemodewire.HostResponsePayload, bool) {
	if sv, ok := errors.AsType[*singlecall.SchemaValidationError](err); ok {
		msg, structured := EnrichSchemaValidationError(sv, rawReply)
		return codemodewire.HostResponsePayload{
			OK: false,
			Error: &codemodewire.HostError{
				Name:              "SchemaValidationError",
				Code:              sv.Stage,
				Message:           msg,
				StructuredContent: structured,
			},
		}, true
	}
	return codemodewire.HostResponsePayload{}, false
}

func classifyLLMErrorResponse(err error, rawReply string) codemodewire.HostResponsePayload {
	if errors.Is(err, singlecall.ErrOutputTruncated) {
		return toolErrorResponse("llm.query", "output_truncated", err.Error(), map[string]any{"partial_text": rawReply}, "")
	}
	if payload, ok := classifyCommonCallError(err, rawReply); ok {
		return payload
	}
	code := "llm_error"
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		code = "canceled"
	}
	return toolErrorResponse("llm.query", code, err.Error(), nil, "")
}

func classifyAgentErrorResponse(op string, err error) codemodewire.HostResponsePayload {
	if payload, ok := classifyCommonCallError(err, ""); ok {
		return payload
	}
	if errors.Is(err, ErrAgentsUnavailable) {
		return toolErrorResponse(op, "unavailable", err.Error(), nil, "")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return toolErrorResponse(op, "canceled", err.Error(), nil, "")
	}
	return toolErrorResponse(op, "agent_error", err.Error(), nil, "")
}

func buildCodeLLMRecord(queryID, intent, phase string, res BridgeLLMResult) schema.CodeLLMCallRecord {
	errMsg := ""
	if res.Err != nil {
		errMsg = res.Err.Error()
	}
	rec := schema.CodeLLMCallRecord{
		QueryID:        queryID,
		AttemptGroupID: res.AttemptGroupID,
		Intent:         intent,
		Phase:          phase,
		RequestedRoute: res.RequestedRoute,
		ActualRoute:    res.ActualRoute,
		InputTokens:    res.Usage.InputTokens,
		OutputTokens:   res.Usage.OutputTokens,
		TotalTokens:    int(UsageTotalTokens(res.Usage)),
		DurationMS:     res.DurationMS,
		Status:         singlecall.StatusForError(res.Err),
		Error:          errMsg,
	}
	if res.Usage.CacheReadTokens != nil {
		rec.CacheReadTokens = *res.Usage.CacheReadTokens
	}
	if res.Usage.CacheWriteTokens != nil {
		rec.CacheWriteTokens = *res.Usage.CacheWriteTokens
	}
	if res.Usage.ReasoningTokens != nil {
		rec.ReasoningTokens = *res.Usage.ReasoningTokens
	}
	return rec
}

func classifyLeaseError(err error) string {
	switch {
	case errors.Is(err, ErrWorkerRSSExceeded):
		return "rss_exceeded"
	case errors.Is(err, codemodewire.ErrFrameTooLarge):
		return "frame_too_large"
	case errors.Is(err, ErrDaemonRestartRequired):
		return "daemon_restart_required"
	default:
		return "worker_error"
	}
}
