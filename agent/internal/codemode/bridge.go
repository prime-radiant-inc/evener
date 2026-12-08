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
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

//go:embed bootstrap.js
var embeddedBootstrapJS string

// BootstrapJS returns the embedded JavaScript runtime bootstrap evaluated
// inside every _code-worker during init handshake.
func BootstrapJS() string {
	return embeddedBootstrapJS
}

const (
	// DefaultMaxUncompressedOutputBytes caps total streamed cell_output bytes
	// accepted per cell before dropping excess output with a truncation marker (8 MiB).
	DefaultMaxUncompressedOutputBytes = 8 << 20

	// DefaultMaxNestedToolCalls caps tools.* calls per cell.
	DefaultMaxNestedToolCalls = 128

	// DefaultMaxLLMQueries caps llm.query calls per cell.
	DefaultMaxLLMQueries = 64

	// DefaultMaxLLMConcurrency caps simultaneous in-flight llm.query calls per cell.
	DefaultMaxLLMConcurrency = 16

	// DefaultMaxLLMPromptChars caps prompt byte/rune length per llm.query call.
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

	// DefaultTimeoutMS is the default per-cell execution timeout (5 minutes),
	// comfortably above tools.shell's 120s default foreground auto-background
	// threshold so long commands promote cleanly instead of racing the cell timer.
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
	JobID  string
	Status string
}

// BridgeToolRequest describes one tools.<name>(args) host RPC.
type BridgeToolRequest struct {
	CallID        string
	Name          string
	Args          json.RawMessage
	Phase         string
	OrderTicket   any
	PauseTimer    func(bool)
	ExtendTimeout func(minRemaining time.Duration)
	OnHookStop    func(reason string)
}

// ToolOrderEnqueuer may optionally be implemented by a BridgeHost to reserve
// FIFO read/write scheduling slots synchronously in host_call frame arrival order.
type ToolOrderEnqueuer interface {
	EnqueueTool(canonicalName string) any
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
	PrivateEvidence bool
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
	OffsetBytes  int64  `json:"offsetBytes"` //nolint:tagliatelle // JS artifacts.* API contract is camelCase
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
	Op           string // "stat" | "read" | "lines" | "search"
	Ref          string
	OffsetBytes  int64
	MaxBytes     int
	StartLine    int
	Count        int
	Pattern      string
	Limit        int
	IgnoreCase   bool
	ContextLines int
	Phase        string
	OnHookStop   func(reason string)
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
	Cache           *bool
	Repair          *bool
	Intent          string
	Phase           string
}

// BridgeAgentBudget optionally attaches a tighter nested RootCodeBudget child
// scope to an inline delegate launched via agents.run or agents.spawn.
type BridgeAgentBudget struct {
	MaxTokens     int64 `json:"max_tokens,omitempty"`
	MaxLLMQueries int   `json:"max_llm_queries,omitempty"`
	MaxAgentRuns  int   `json:"max_agent_runs,omitempty"`
	WallclockMS   int   `json:"wallclock_ms,omitempty"`
}

func (b *BridgeAgentBudget) validate() error {
	if b == nil {
		return nil
	}
	if b.MaxTokens < 0 || b.MaxLLMQueries < 0 || b.MaxAgentRuns < 0 || b.WallclockMS < 0 {
		return errors.New("budget fields must be positive integers")
	}
	return nil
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
	Budget              *BridgeAgentBudget  `json:"budget,omitempty"`
	Isolation           string              `json:"isolation,omitempty"`
	Tools               []string            `json:"tools,omitempty"`
	Sandbox             string              `json:"sandbox,omitempty"`
	TimeoutMS           int                 `json:"timeout_ms,omitempty"`
	Intent              string              `json:"intent,omitempty"`
	Phase               string              `json:"phase,omitempty"`
	OnHookStop          func(reason string) `json:"-"`
}

// BridgeAgentSendRequest describes one agents.send host RPC resuming a settled
// child delegate with a follow-up message.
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
	ChildSessionID  string                      `json:"-"`
	AgentType       string                      `json:"-"`
	Model           string                      `json:"-"`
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

// BridgeHost provides the session-side capabilities invoked by ExecuteCell.
type BridgeHost interface {
	ExecTool(ctx context.Context, req BridgeToolRequest) BridgeToolResult
	ArtifactOp(ctx context.Context, req BridgeArtifactRequest) (any, error)
	LLMQuery(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult
	AgentRun(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error)
	AgentSpawn(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentSpawnResult, error)
	AgentWait(ctx context.Context, id string) (BridgeAgentResult, error)
	AgentStop(ctx context.Context, id string) (any, error)
	AgentSend(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error)
	OnPhase(phase string, timestampMS int64)
	OnLog(message, phase string)
	RetainArtifact(data []byte) (string, error)
}

// CellRequest configures one run_code cell execution over an acquired WorkerLease.
type CellRequest struct {
	CellID           string
	OuterCallID      string
	CellGen          uint64
	Code             string
	TimeoutMS        int
	MaxOutputTokens  int
	MaxOutputChars   int
	SkipSnapshot     bool
	InitiallyTainted bool

	Lease     *WorkerLease
	Host      BridgeHost
	Catalog   *Catalog
	Budget    *RootCodeBudget
	Workspace *WorkspaceStore
	Limits    CellLimits
	Clock     clock.Clock
}

// CellResult carries the projected output, structured execution evidence,
// workspace checkpoint generation, media forwarding, settled jobs, and worker
// disposition produced by ExecuteCell.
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
	PrivateTainted        bool
	HookStopped           bool
	HookStopReason        string
	OutputCappedAtIngress bool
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
	seen := make(map[string]bool)
	var refs []blobRestoreRef
	if json.Unmarshal(snap, &env) == nil && len(env.Blobs) > 0 {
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

	var root any
	if json.Unmarshal(snap, &root) != nil {
		return nil
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["$t"] == "blob" {
				id, _ := x["blob_id"].(string)
				if id == "" {
					id, _ = x["id"].(string)
				}
				kind, _ := x["kind"].(string)
				if kind == "" {
					kind = "string"
				}
				if id != "" && !seen[id] {
					seen[id] = true
					refs = append(refs, blobRestoreRef{ID: id, Kind: kind})
				}
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, elem := range x {
				walk(elem)
			}
		}
	}
	walk(root)
	return refs
}

// rewriteSnapshotBlobIDs replaces worker-local blob IDs in the structured-clone
// snapshot with daemon-computed SHA-256 hashes.
func rewriteSnapshotBlobIDs(snap []byte, idToHash map[string]string) ([]byte, error) {
	if len(idToHash) == 0 {
		return snap, nil
	}
	var root map[string]any
	if err := json.Unmarshal(snap, &root); err != nil {
		return nil, fmt.Errorf("decode snapshot for blob hash rewrite: %w", err)
	}
	if blobsRaw, ok := root["blobs"].([]any); ok {
		for _, item := range blobsRaw {
			if bm, ok := item.(map[string]any); ok {
				if id, ok := bm["id"].(string); ok {
					if hash, mapped := idToHash[id]; mapped {
						bm["id"] = hash
					}
				}
			}
		}
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["$t"] == "blob" {
				if id, ok := x["blob_id"].(string); ok {
					if hash, mapped := idToHash[id]; mapped {
						x["blob_id"] = hash
					}
				} else if id, ok := x["id"].(string); ok {
					if hash, mapped := idToHash[id]; mapped {
						x["id"] = hash
					}
				}
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, elem := range x {
				walk(elem)
			}
		}
	}
	walk(root["bindings"])
	return json.Marshal(root)
}

type pauseableTimer struct {
	clk         clock.Clock
	onExpire    func()
	mu          sync.Mutex
	remaining   time.Duration
	startedAt   time.Time
	pausedCount int
	running     bool
	stopped     bool
	timer       clock.Timer
	gen         uint64
}

func newPauseableTimer(clk clock.Clock, d time.Duration, onExpire func()) *pauseableTimer {
	if clk == nil {
		clk = clock.Real()
	}
	return &pauseableTimer{
		clk:       clk,
		remaining: d,
		onExpire:  onExpire,
	}
}

func (t *pauseableTimer) Start() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.stopped || t.running || t.pausedCount > 0 || t.remaining <= 0 {
		t.mu.Unlock()
		return
	}
	t.armLocked()
	t.mu.Unlock()
}

func (t *pauseableTimer) armLocked() {
	t.gen++
	gen := t.gen
	t.startedAt = t.clk.Now()
	t.running = true
	t.timer = t.clk.AfterFunc(t.remaining, func() {
		t.mu.Lock()
		if t.stopped || !t.running || t.gen != gen {
			t.mu.Unlock()
			return
		}
		t.running = false
		t.remaining = 0
		cb := t.onExpire
		t.mu.Unlock()
		if cb != nil {
			cb()
		}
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

// ExtendToAtLeast raises the timer's remaining budget to at least minRemaining
// (clamped by maxRemaining) when the cell is still running. It returns true
// and the new remaining duration when the deadline moved forward.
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
	reqID   string
	payload codemodewire.HostResponsePayload
}

type blobUploadResult struct {
	hash  string
	bytes int64
	err   error
}

type inboundBlobStream struct {
	pw      *io.PipeWriter
	done    chan blobUploadResult
	nextSeq int
	closed  bool
}

// ExecuteCell runs one async JS cell over req.Lease, multiplexing concurrent
// host calls while enforcing ingress caps, VM-suspension CPU permit handoff,
// pauseable timers, blob streaming/checkpoint staging, and a strict settlement
// fence that cancels and joins every in-flight host call before returning.
func ExecuteCell(outerTurnCtx context.Context, req CellRequest) CellResult {
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	clk := req.Clock
	if clk == nil {
		clk = clock.Real()
	}
	limits := req.Limits.withDefaults()
	startTime := clk.Now()

	res := CellResult{
		PrivateTainted: req.InitiallyTainted,
		Evidence: schema.CodeCallEvidence{
			OuterCallID: req.OuterCallID,
			CellID:      req.CellID,
		},
	}
	if req.Lease == nil || req.Host == nil {
		res.Status = "error"
		res.ErrorCode = "unavailable"
		res.ErrorMessage = "code worker lease or bridge host unavailable"
		res.Output = res.ErrorMessage
		res.FullOutput = res.ErrorMessage
		res.Evidence.Status = res.Status
		return res
	}

	explicitTimeout := req.TimeoutMS > 0
	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = limits.DefaultTimeoutMS
	}
	timeoutMS = min(timeoutMS, limits.MaxTimeoutMS)
	var effectiveTimeoutMS atomic.Int64
	effectiveTimeoutMS.Store(int64(timeoutMS))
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
	if req.Budget != nil {
		cellCtx = WithRootBudget(cellCtx, req.Budget)
	}

	timeoutCh := make(chan struct{})
	var timeoutOnce sync.Once
	timer := newPauseableTimer(clk, time.Duration(timeoutMS)*time.Millisecond, func() {
		timeoutOnce.Do(func() {
			close(timeoutCh)
		})
	})

	hookStopCh := make(chan string, 1)
	var hookStopOnce sync.Once
	var hookStoppedFlag atomic.Bool
	notifyHookStop := func(reason string) {
		hookStoppedFlag.Store(true)
		hookStopOnce.Do(func() {
			hookStopCh <- reason
		})
	}

	evalFrame, err := codemodewire.NewFrame(codemodewire.FrameEvalCell, epoch, cellGen, evalReqID, codemodewire.EvalCellPayload{
		Code:         req.Code,
		SkipSnapshot: req.SkipSnapshot || req.InitiallyTainted,
	})
	if err != nil {
		cellCancel()
		res.Status = "error"
		res.ErrorCode = "protocol_error"
		res.ErrorMessage = err.Error()
		res.Output = res.ErrorMessage
		res.FullOutput = res.ErrorMessage
		res.Evidence.Status = res.Status
		return res
	}
	if err := req.Lease.WriteFrame(evalFrame); err != nil {
		cellCancel()
		res.Status = "error"
		res.DiscardWorker = true
		res.ErrorCode = classifyLeaseError(err)
		res.ErrorMessage = err.Error()
		res.Output = res.ErrorMessage
		res.FullOutput = res.ErrorMessage
		res.Evidence.Status = res.Status
		return res
	}

	timer.Start()

	frameCh := make(chan frameRead, 32)
	stopRead := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			f, readErr := req.Lease.ReadFrame()
			if readErr != nil {
				select {
				case frameCh <- frameRead{err: readErr}:
				case <-stopRead:
				}
				return
			}
			select {
			case frameCh <- frameRead{frame: f}:
			case <-stopRead:
				return
			}
			if f.Type == codemodewire.FrameCellDone && f.WorkerEpoch == epoch && f.CellGen == cellGen {
				return
			}
		}
	}()

	replyCh := make(chan hostReply, limits.MaxOutstandingHostCalls+8)
	loopDone := make(chan struct{})
	var hostCallWG sync.WaitGroup
	var blobWG sync.WaitGroup

	// Concurrency semaphores for llm.* and agents.*
	llmSem := make(chan struct{}, limits.MaxLLMConcurrency)
	agentSem := make(chan struct{}, limits.MaxAgentConcurrency)

	// Shared mutable cell state protected by stateMu (written by host-call goroutines).
	var stateMu sync.Mutex
	mediaHandles := make(map[string]*BridgeMedia)
	var mediaSeq atomic.Uint64
	var querySeq atomic.Uint64
	var chosenMedia *BridgeMedia
	var settledJobs []BridgeSettledJob
	var launchedHandles []string
	var privateTainted atomic.Bool
	if req.InitiallyTainted {
		privateTainted.Store(true)
	}
	var phases []schema.CodePhaseRecord
	var toolCalls []schema.CodeToolCallRecord
	var llmCalls []schema.CodeLLMCallRecord
	var agentCalls []schema.CodeAgentCallRecord
	inFlightLabels := make(map[string]string)
	trackInFlight := func(reqID, label string) func() {
		stateMu.Lock()
		inFlightLabels[reqID] = label
		stateMu.Unlock()
		return func() {
			stateMu.Lock()
			delete(inFlightLabels, reqID)
			stateMu.Unlock()
		}
	}
	snapshotInFlightLabels := func() []string {
		stateMu.Lock()
		defer stateMu.Unlock()
		out := make([]string, 0, len(inFlightLabels))
		for _, label := range inFlightLabels {
			out = append(out, label)
		}
		return out
	}

	// Main-loop-owned ingress & blob state.
	var outputBuf strings.Builder
	var outputBytes int64
	var outputCapped bool
	var inFlight int
	var nestedToolCount int
	var llmQueryCount int
	var agentRunCount int

	blobStreams := make(map[string]*inboundBlobStream)
	completedBlobs := make(map[string]string) // workerBlobID -> daemon SHA-256 hex
	var totalBlobBytes int64
	var blobUploadErr error

	closeAllBlobStreams := func(abortErr error) {
		for _, bs := range blobStreams {
			if !bs.closed {
				bs.closed = true
				_ = bs.pw.CloseWithError(abortErr)
			}
		}
		blobWG.Wait()
	}

	sendReply := func(reqID string, payload codemodewire.HostResponsePayload) {
		select {
		case replyCh <- hostReply{reqID: reqID, payload: payload}:
		case <-cellCtx.Done():
		case <-loopDone:
		}
	}

	writeHostResponse := func(rep hostReply) error {
		if !req.Lease.HasCPUPermit() {
			if err := req.Lease.AcquireCPUPermit(cellCtx); err != nil {
				return err
			}
		}
		frame, err := codemodewire.NewFrame(codemodewire.FrameHostResponse, epoch, cellGen, rep.reqID, rep.payload)
		if err != nil {
			return err
		}
		err = req.Lease.WriteFrame(frame)
		if errors.Is(err, codemodewire.ErrFrameTooLarge) {
			// Oversized host replies must never tear down the worker or abort the
			// cell: deliver a catchable ToolError so JS can narrow or page instead.
			fallback := codemodewire.HostResponsePayload{
				OK: false,
				Error: &codemodewire.HostError{
					Name:    "ToolError",
					Code:    "response_too_large",
					Message: fmt.Sprintf("host response exceeded wire frame limit (%d bytes); narrow query, lower limit/count, or page via artifacts.read/lines/search", codemodewire.MaxFrameBytes),
				},
			}
			frame, err = codemodewire.NewFrame(codemodewire.FrameHostResponse, epoch, cellGen, rep.reqID, fallback)
			if err != nil {
				return err
			}
			return req.Lease.WriteFrame(frame)
		}
		return err
	}

	handleBlobChunk := func(ch codemodewire.BlobChunkPayload) {
		if blobUploadErr != nil || req.Workspace == nil || privateTainted.Load() {
			return
		}
		if ch.BlobID == "" {
			blobUploadErr = errors.New("codemode: empty blob_id in blob_chunk")
			return
		}
		raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
		if err != nil {
			blobUploadErr = fmt.Errorf("decode blob %q chunk %d: %w", ch.BlobID, ch.Seq, err)
			return
		}
		totalBlobBytes += int64(len(raw))
		if totalBlobBytes > MaxBlobBytes {
			blobUploadErr = ErrBlobQuotaExceeded
			return
		}
		bs, ok := blobStreams[ch.BlobID]
		if !ok {
			if ch.Seq != 0 {
				blobUploadErr = fmt.Errorf("out-of-order blob %q chunk seq %d", ch.BlobID, ch.Seq)
				return
			}
			pr, pw := io.Pipe()
			done := make(chan blobUploadResult, 1)
			bs = &inboundBlobStream{pw: pw, done: done}
			blobStreams[ch.BlobID] = bs
			blobWG.Go(func() {
				hash, written, putErr := req.Workspace.PutBlobStream(pr, MaxBlobBytes)
				_ = pr.Close()
				done <- blobUploadResult{hash: hash, bytes: written, err: putErr}
			})
		}
		if ch.Seq != bs.nextSeq {
			blobUploadErr = fmt.Errorf("out-of-order blob %q chunk seq %d want %d", ch.BlobID, ch.Seq, bs.nextSeq)
			return
		}
		bs.nextSeq++
		if len(raw) > 0 {
			if _, err := bs.pw.Write(raw); err != nil {
				blobUploadErr = err
				return
			}
		}
		if ch.EOF {
			bs.closed = true
			_ = bs.pw.Close()
			upload := <-bs.done
			if upload.err != nil {
				blobUploadErr = upload.err
				return
			}
			completedBlobs[ch.BlobID] = upload.hash
		}
	}

	dispatchHostCall := func(frame codemodewire.Frame) {
		var hc codemodewire.HostCallPayload
		if err := codemodewire.DecodePayload(frame, &hc); err != nil {
			_ = writeHostResponse(hostReply{
				reqID: frame.ReqID,
				payload: codemodewire.HostResponsePayload{
					OK:    false,
					Error: &codemodewire.HostError{Name: "HostError", Code: "bad_request", Message: err.Error()},
				},
			})
			return
		}

		// Synchronous, non-blocking metadata/control methods execute immediately
		// without consuming an in-flight goroutine slot.
		switch hc.Method {
		case "tools_list":
			items := []CatalogListItem{}
			if req.Catalog != nil {
				items = req.Catalog.List()
			}
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(items)})
			return
		case "tools_search":
			var args struct {
				Query     string `json:"query"`
				Limit     int    `json:"limit"`
				Namespace string `json:"namespace"`
			}
			_ = json.Unmarshal(hc.Args, &args)
			items := []CatalogListItem{}
			if req.Catalog != nil {
				items = req.Catalog.Search(args.Query, args.Limit, args.Namespace)
			}
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(items)})
			return
		case "tools_describe":
			var args struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(hc.Args, &args)
			if req.Catalog == nil {
				_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: toolErrorResponse(args.Name, "not_found", ErrToolNotFound.Error(), nil, "")})
				return
			}
			dts, err := req.Catalog.Describe(args.Name)
			if err != nil {
				_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: toolErrorResponse(args.Name, "not_found", err.Error(), nil, "")})
				return
			}
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(dts)})
			return
		case "budget":
			var snap BudgetSnapshot
			if req.Budget != nil {
				snap = req.Budget.Snapshot()
			}
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(snap)})
			return
		case "phase":
			var args struct {
				Phase string `json:"phase"`
			}
			_ = json.Unmarshal(hc.Args, &args)
			tsMS := clk.Now().UnixMilli()
			stateMu.Lock()
			phases = append(phases, schema.CodePhaseRecord{Phase: args.Phase, TimestampMS: tsMS})
			stateMu.Unlock()
			req.Host.OnPhase(args.Phase, tsMS)
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"phase": args.Phase})})
			return
		case "log":
			var args struct {
				Message string `json:"message"`
				Phase   string `json:"phase"`
			}
			_ = json.Unmarshal(hc.Args, &args)
			req.Host.OnLog(args.Message, args.Phase)
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(true)})
			return
		case "image":
			var args struct {
				MediaRef string `json:"mediaRef"` //nolint:tagliatelle // JS image(mediaRef) API contract is camelCase
			}
			_ = json.Unmarshal(hc.Args, &args)
			stateMu.Lock()
			if chosenMedia != nil {
				stateMu.Unlock()
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: limitErrorResponse("image_limit", "at most 1 image or PDF attachment may be forwarded per run_code cell"),
				})
				return
			}
			media, ok := mediaHandles[args.MediaRef]
			if !ok || media == nil {
				stateMu.Unlock()
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("image", "not_found", fmt.Sprintf("unknown mediaRef %q (mediaRef handles are scoped to the run_code cell that called tools.read_file; call tools.read_file and await image(r) in the same cell)", args.MediaRef), nil, ""),
				})
				return
			}
			chosenMedia = media
			stateMu.Unlock()
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"attached": true, "mediaRef": args.MediaRef})})
			return
		}

		// Enforce max_outstanding_host_calls BEFORE spawning any async goroutine.
		if inFlight >= limits.MaxOutstandingHostCalls {
			_ = writeHostResponse(hostReply{
				reqID:   frame.ReqID,
				payload: limitErrorResponse("max_outstanding_host_calls", fmt.Sprintf("max outstanding host calls (%d) exceeded", limits.MaxOutstandingHostCalls)),
			})
			return
		}

		// Fence any new nested call once a PostToolUse hook has requested stop.
		if hookStoppedFlag.Load() {
			_ = writeHostResponse(hostReply{
				reqID:   frame.ReqID,
				payload: toolErrorResponse(hc.Method, "hook_stopped", "nested call fenced after post-tool hook requested stop", nil, ""),
			})
			return
		}

		switch hc.Method {
		case "tool":
			if nestedToolCount >= limits.MaxNestedToolCalls {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: limitErrorResponse("max_nested_tool_calls", fmt.Sprintf("max nested tool calls (%d) exceeded", limits.MaxNestedToolCalls)),
				})
				return
			}
			var args struct {
				Name  string          `json:"name"`
				Args  json.RawMessage `json:"args"`
				Phase string          `json:"phase"`
			}
			if err := json.Unmarshal(hc.Args, &args); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("", "validation", err.Error(), nil, ""),
				})
				return
			}
			canonical := args.Name
			resolvedInCatalog := false
			if req.Catalog != nil {
				if entry, ok := req.Catalog.Resolve(args.Name); ok {
					canonical = entry.CanonicalName
					resolvedInCatalog = true
				}
			}
			var orderTicket any
			if enqueuer, ok := req.Host.(ToolOrderEnqueuer); ok {
				orderTicket = enqueuer.EnqueueTool(canonical)
			}
			nestedToolCount++
			inFlight++
			extendTimeout := func(minRemaining time.Duration) {
				if explicitTimeout || minRemaining <= 0 {
					return
				}
				elapsed := max(clk.Now().Sub(startTime), 0)
				maxRemaining := max(time.Duration(limits.MaxTimeoutMS)*time.Millisecond-elapsed, 0)
				if extended, newRem := timer.ExtendToAtLeast(minRemaining, maxRemaining); extended {
					newTotal := min(int64((elapsed+newRem)/time.Millisecond), int64(limits.MaxTimeoutMS))
					for {
						cur := effectiveTimeoutMS.Load()
						if newTotal <= cur || effectiveTimeoutMS.CompareAndSwap(cur, newTotal) {
							break
						}
					}
				}
			}
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "tool:"+canonical)
				defer untrack()
				out := req.Host.ExecTool(cellCtx, BridgeToolRequest{
					CallID:        frame.ReqID,
					Name:          canonical,
					Args:          args.Args,
					Phase:         args.Phase,
					OrderTicket:   orderTicket,
					PauseTimer:    timer.Pause,
					ExtendTimeout: extendTimeout,
					OnHookStop:    notifyHookStop,
				})
				if out.PrivateEvidence {
					privateTainted.Store(true)
				}
				if out.HookStopped {
					notifyHookStop(out.HookStopReason)
				}
				stateMu.Lock()
				if out.Record.Tool != "" {
					toolCalls = append(toolCalls, out.Record)
				}
				if out.SettledJob != nil && out.SettledJob.JobID != "" {
					settledJobs = append(settledJobs, *out.SettledJob)
				}
				if out.LaunchedHandle != "" {
					launchedHandles = append(launchedHandles, out.LaunchedHandle)
				}
				var mediaDesc map[string]any
				if out.OK && out.Media != nil && len(out.Media.Data) > 0 {
					ref := fmt.Sprintf("media_%d_%d", cellGen, mediaSeq.Add(1))
					mediaHandles[ref] = out.Media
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
				stateMu.Unlock()

				if !out.OK {
					errMsg := out.ErrorMessage
					structuredErr := out.StructuredError
					if !resolvedInCatalog && out.ErrorCode == "rejected" && req.Catalog != nil {
						var suggestions []string
						errMsg, suggestions = EnrichUnknownToolError(req.Catalog, args.Name, errMsg)
						if len(suggestions) > 0 && structuredErr == nil {
							structuredErr = map[string]any{"suggestions": suggestions}
						}
					} else if out.ErrorCode == "validation" && req.Catalog != nil {
						var dts string
						lookupName := canonical
						if !resolvedInCatalog && out.Record.Tool != "" {
							lookupName = out.Record.Tool
						}
						errMsg, dts = EnrichValidationToolError(req.Catalog, lookupName, errMsg)
						if dts != "" && structuredErr == nil {
							structuredErr = map[string]any{"signature": dts}
						}
					}
					sendReply(frame.ReqID, toolErrorResponse(args.Name, out.ErrorCode, errMsg, structuredErr, out.ArtifactRef))
					return
				}
				if mediaDesc != nil {
					sendReply(frame.ReqID, okJSONResponse(mediaDesc))
					return
				}
				val := out.Value
				if out.BreakerHint != "" {
					if m, ok := val.(map[string]any); ok {
						cloned := make(map[string]any, len(m)+1)
						maps.Copy(cloned, m)
						cloned["breakerHint"] = out.BreakerHint
						val = cloned
					}
				}
				sendReply(frame.ReqID, okJSONResponse(val))
			})

		case "artifact":
			if nestedToolCount >= limits.MaxNestedToolCalls {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: limitErrorResponse("max_nested_tool_calls", fmt.Sprintf("max nested tool calls (%d) exceeded", limits.MaxNestedToolCalls)),
				})
				return
			}
			nestedToolCount++
			inFlight++
			hostCallWG.Go(func() {
				raw, err := decodeArtifactArgs(hc.Args)
				if err != nil {
					sendReply(frame.ReqID, toolErrorResponse("read_transcript", "validation", err.Error()+" (artifacts.* options use camelCase: offsetBytes, maxBytes, startLine, count, limit, ignoreCase, contextLines)", nil, ""))
					return
				}
				untrack := trackInFlight(frame.ReqID, "artifact:"+raw.Op)
				defer untrack()
				artStart := clk.Now()
				val, err := req.Host.ArtifactOp(cellCtx, BridgeArtifactRequest{
					Op:           raw.Op,
					Ref:          raw.Ref,
					OffsetBytes:  raw.OffsetBytes,
					MaxBytes:     raw.MaxBytes,
					StartLine:    raw.StartLine,
					Count:        raw.Count,
					Pattern:      raw.Pattern,
					Limit:        raw.Limit,
					IgnoreCase:   raw.IgnoreCase,
					ContextLines: raw.ContextLines,
					Phase:        raw.Phase,
					OnHookStop:   notifyHookStop,
				})
				durMS := max(clk.Now().Sub(artStart).Milliseconds(), 0)
				rec := schema.CodeToolCallRecord{
					CallID:     frame.ReqID,
					Tool:       "read_transcript",
					Phase:      raw.Phase,
					OK:         err == nil,
					DurationMS: durMS,
				}
				if err != nil {
					code := "tool_error"
					if te, ok := errors.AsType[*ArtifactHostError](err); ok && te.Code != "" {
						code = te.Code
					}
					rec.ErrorCode = code
					stateMu.Lock()
					toolCalls = append(toolCalls, rec)
					stateMu.Unlock()
					sendReply(frame.ReqID, toolErrorResponse("read_transcript", code, err.Error(), nil, ""))
					return
				}
				stateMu.Lock()
				toolCalls = append(toolCalls, rec)
				stateMu.Unlock()
				sendReply(frame.ReqID, okJSONResponse(val))
			})

		case "llm_query":
			if llmQueryCount >= limits.MaxLLMQueries {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: limitErrorResponse("max_llm_queries", fmt.Sprintf("max llm queries (%d) exceeded for cell", limits.MaxLLMQueries)),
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
				Cache           *bool          `json:"cache"`
				Repair          *bool          `json:"repair"`
				Intent          string         `json:"intent"`
				Phase           string         `json:"phase"`
			}
			if err := json.Unmarshal(hc.Args, &raw); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("llm.query", "validation", err.Error(), nil, ""),
				})
				return
			}
			if utf8.RuneCountInString(raw.Prompt) > limits.MaxLLMPromptChars {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: limitErrorResponse("max_llm_prompt_chars", fmt.Sprintf("llm.query prompt exceeds %d characters", limits.MaxLLMPromptChars)),
				})
				return
			}
			llmQueryCount++
			inFlight++
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "llm.query")
				defer untrack()
				select {
				case llmSem <- struct{}{}:
					defer func() { <-llmSem }()
				case <-cellCtx.Done():
					sendReply(frame.ReqID, toolErrorResponse("llm.query", "canceled", cellCtx.Err().Error(), nil, ""))
					return
				}
				qid := fmt.Sprintf("q_%s_%d", req.CellID, querySeq.Add(1))
				qRes := req.Host.LLMQuery(cellCtx, BridgeLLMRequest{
					QueryID:         qid,
					Prompt:          raw.Prompt,
					System:          raw.System,
					Model:           raw.Model,
					ReasoningEffort: raw.ReasoningEffort,
					Schema:          raw.Schema,
					MaxTokens:       raw.MaxTokens,
					Cache:           raw.Cache,
					Repair:          raw.Repair,
					Intent:          raw.Intent,
					Phase:           raw.Phase,
				})
				rec := buildCodeLLMRecord(qid, raw.Intent, raw.Phase, qRes)
				stateMu.Lock()
				llmCalls = append(llmCalls, rec)
				stateMu.Unlock()

				if qRes.Err != nil {
					sendReply(frame.ReqID, classifyLLMErrorResponse(qRes.Err, qRes.Text))
					return
				}
				if raw.Schema != nil || qRes.HasSchema {
					sendReply(frame.ReqID, okJSONResponse(qRes.Data))
					return
				}
				sendReply(frame.ReqID, okJSONResponse(qRes.Text))
			})

		case "agent_run":
			if agentRunCount >= limits.MaxAgentRuns {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: limitErrorResponse("max_agent_runs", fmt.Sprintf("max agent runs (%d) exceeded for cell", limits.MaxAgentRuns)),
				})
				return
			}
			var agentReq BridgeAgentRunRequest
			if err := json.Unmarshal(hc.Args, &agentReq); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.run", "validation", err.Error(), nil, ""),
				})
				return
			}
			if err := agentReq.Budget.validate(); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.run", "validation", err.Error(), nil, ""),
				})
				return
			}
			agentRunCount++
			inFlight++
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "agents.run")
				defer untrack()
				select {
				case agentSem <- struct{}{}:
					defer func() { <-agentSem }()
				case <-cellCtx.Done():
					sendReply(frame.ReqID, toolErrorResponse("agents.run", "canceled", cellCtx.Err().Error(), nil, ""))
					return
				}
				timer.Pause(true)
				defer timer.Pause(false)

				agentReq.OnHookStop = notifyHookStop
				aRes, err := req.Host.AgentRun(cellCtx, agentReq)
				if err != nil {
					if !hookStoppedFlag.Load() {
						sendReply(frame.ReqID, classifyAgentErrorResponse("agents.run", err))
					}
					return
				}
				stateMu.Lock()
				if aRes.Record != nil {
					agentCalls = append(agentCalls, *aRes.Record)
				} else if aRes.DelegateID != "" {
					agentCalls = append(agentCalls, schema.CodeAgentCallRecord{
						DelegateID:     aRes.DelegateID,
						ChildSessionID: aRes.ChildSessionID,
						AgentType:      aRes.AgentType,
						Model:          aRes.Model,
						Intent:         agentReq.Intent,
						Phase:          agentReq.Phase,
						Status:         aRes.Status,
						TranscriptRef:  aRes.TranscriptRef,
						Worktree:       aRes.Worktree,
						DurationMS:     aRes.DurationMS,
					})
				}
				stateMu.Unlock()
				if hookStoppedFlag.Load() {
					return
				}
				sendReply(frame.ReqID, okJSONResponse(aRes))
			})

		case "agent_send":
			var sendReq BridgeAgentSendRequest
			if err := json.Unmarshal(hc.Args, &sendReq); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.send", "validation", err.Error(), nil, ""),
				})
				return
			}
			if strings.TrimSpace(sendReq.DelegateID) == "" || strings.TrimSpace(sendReq.Message) == "" {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.send", "validation", "delegate_id and message are required", nil, ""),
				})
				return
			}
			inFlight++
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "agents.send")
				defer untrack()
				select {
				case agentSem <- struct{}{}:
					defer func() { <-agentSem }()
				case <-cellCtx.Done():
					sendReply(frame.ReqID, toolErrorResponse("agents.send", "canceled", cellCtx.Err().Error(), nil, ""))
					return
				}
				timer.Pause(true)
				defer timer.Pause(false)

				sendReq.OnHookStop = notifyHookStop
				aRes, err := req.Host.AgentSend(cellCtx, sendReq)
				if err != nil {
					if !hookStoppedFlag.Load() {
						sendReply(frame.ReqID, classifyAgentErrorResponse("agents.send", err))
					}
					return
				}
				stateMu.Lock()
				if aRes.Record != nil {
					agentCalls = append(agentCalls, *aRes.Record)
				} else if aRes.DelegateID != "" {
					agentCalls = append(agentCalls, schema.CodeAgentCallRecord{
						DelegateID:     aRes.DelegateID,
						ChildSessionID: aRes.ChildSessionID,
						AgentType:      aRes.AgentType,
						Model:          aRes.Model,
						Intent:         sendReq.Intent,
						Phase:          sendReq.Phase,
						Status:         aRes.Status,
						TranscriptRef:  aRes.TranscriptRef,
						Worktree:       aRes.Worktree,
						DurationMS:     aRes.DurationMS,
					})
				}
				stateMu.Unlock()
				if hookStoppedFlag.Load() {
					return
				}
				sendReply(frame.ReqID, okJSONResponse(aRes))
			})

		case "agent_spawn":
			if agentRunCount >= limits.MaxAgentRuns {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: limitErrorResponse("max_agent_runs", fmt.Sprintf("max agent runs (%d) exceeded for cell", limits.MaxAgentRuns)),
				})
				return
			}
			var agentReq BridgeAgentRunRequest
			if err := json.Unmarshal(hc.Args, &agentReq); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.spawn", "validation", err.Error(), nil, ""),
				})
				return
			}
			if err := agentReq.Budget.validate(); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.spawn", "validation", err.Error(), nil, ""),
				})
				return
			}
			agentRunCount++
			inFlight++
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "agents.spawn")
				defer untrack()
				select {
				case agentSem <- struct{}{}:
					defer func() { <-agentSem }()
				case <-cellCtx.Done():
					sendReply(frame.ReqID, toolErrorResponse("agents.spawn", "canceled", cellCtx.Err().Error(), nil, ""))
					return
				}
				agentReq.OnHookStop = notifyHookStop
				spawned, err := req.Host.AgentSpawn(cellCtx, agentReq)
				if err != nil {
					if !hookStoppedFlag.Load() {
						sendReply(frame.ReqID, classifyAgentErrorResponse("agents.spawn", err))
					}
					return
				}
				if spawned.ID != "" {
					stateMu.Lock()
					launchedHandles = append(launchedHandles, spawned.ID)
					stateMu.Unlock()
				}
				if hookStoppedFlag.Load() {
					return
				}
				sendReply(frame.ReqID, okJSONResponse(spawned))
			})

		case "agent_wait":
			var args struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(hc.Args, &args); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.wait", "validation", err.Error(), nil, ""),
				})
				return
			}
			inFlight++
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "agents.wait")
				defer untrack()
				timer.Pause(true)
				defer timer.Pause(false)
				aRes, err := req.Host.AgentWait(cellCtx, args.ID)
				stateMu.Lock()
				if err == nil {
					if aRes.Record != nil {
						agentCalls = append(agentCalls, *aRes.Record)
					} else if aRes.DelegateID != "" {
						agentCalls = append(agentCalls, schema.CodeAgentCallRecord{
							DelegateID:     aRes.DelegateID,
							ChildSessionID: aRes.ChildSessionID,
							AgentType:      aRes.AgentType,
							Model:          aRes.Model,
							Status:         aRes.Status,
							TranscriptRef:  aRes.TranscriptRef,
							Worktree:       aRes.Worktree,
							DurationMS:     aRes.DurationMS,
						})
					}
				}
				stateMu.Unlock()
				if err != nil {
					sendReply(frame.ReqID, classifyAgentErrorResponse("agents.wait", err))
					return
				}
				sendReply(frame.ReqID, okJSONResponse(aRes))
			})

		case "agent_stop":
			var args struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(hc.Args, &args); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("agents.stop", "validation", err.Error(), nil, ""),
				})
				return
			}
			inFlight++
			hostCallWG.Go(func() {
				out, err := req.Host.AgentStop(cellCtx, args.ID)
				if err != nil {
					sendReply(frame.ReqID, classifyAgentErrorResponse("agents.stop", err))
					return
				}
				sendReply(frame.ReqID, okJSONResponse(out))
			})

		case "sleep":
			var args struct {
				MS float64 `json:"ms"`
			}
			if err := json.Unmarshal(hc.Args, &args); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("sleep", "validation", err.Error(), nil, ""),
				})
				return
			}
			if math.IsNaN(args.MS) || math.IsInf(args.MS, 0) || args.MS < 0 || args.MS > MaxSleepMS {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("sleep", "validation", fmt.Sprintf("sleep ms must be between 0 and %d", MaxSleepMS), nil, ""),
				})
				return
			}
			delayMS := int64(args.MS)
			if delayMS == 0 {
				_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"slept_ms": 0})})
				return
			}
			inFlight++
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "sleep")
				defer untrack()
				t := clk.NewTimer(time.Duration(delayMS) * time.Millisecond)
				defer t.Stop()
				select {
				case <-t.C():
					sendReply(frame.ReqID, okJSONResponse(map[string]any{"slept_ms": delayMS}))
				case <-cellCtx.Done():
					sendReply(frame.ReqID, toolErrorResponse("sleep", "canceled", cellCtx.Err().Error(), nil, ""))
				}
			})

		default:
			_ = writeHostResponse(hostReply{
				reqID: frame.ReqID,
				payload: codemodewire.HostResponsePayload{
					OK:    false,
					Error: &codemodewire.HostError{Name: "HostError", Code: "unknown_method", Message: fmt.Sprintf("unknown host method %q", hc.Method)},
				},
			})
		}
	}

	var (
		donePayload   codemodewire.CellDonePayload
		gotCellDone   bool
		pipeErr       error
		timedOut      bool
		outerCanceled bool
		hookStopped   bool
		hookReason    string
	)

	// Main multiplexed cell event loop.
loop:
	for {
		// Prioritize an already-signaled post-tool hook stop over delivering
		// more replies or dispatching subsequent host calls.
		select {
		case reason := <-hookStopCh:
			hookStopped = true
			hookReason = reason
			break loop
		default:
		}

		// Release the CPU permit while the worker VM is suspended awaiting
		// host RPC replies and no inbound/outbound frames are immediately ready.
		if inFlight > 0 && len(frameCh) == 0 && len(replyCh) == 0 && req.Lease.HasCPUPermit() {
			req.Lease.ReleaseCPUPermit()
		}

		select {
		case fr := <-frameCh:
			if fr.err != nil {
				pipeErr = fr.err
				break loop
			}
			f := fr.frame
			if f.WorkerEpoch != epoch || f.CellGen != cellGen {
				continue
			}
			switch f.Type {
			case codemodewire.FrameCellOutput:
				var out codemodewire.CellOutputPayload
				if codemodewire.DecodePayload(f, &out) == nil {
					appendBoundedOutput(&outputBuf, &outputBytes, &outputCapped, limits.MaxUncompressedOutputBytes, out.Data, out.Continuation)
				}
			case codemodewire.FrameBlobChunk:
				var ch codemodewire.BlobChunkPayload
				if err := codemodewire.DecodePayload(f, &ch); err != nil {
					blobUploadErr = err
				} else {
					handleBlobChunk(ch)
				}
			case codemodewire.FrameHostCall:
				dispatchHostCall(f)
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &donePayload); err != nil {
					pipeErr = err
				} else {
					gotCellDone = true
				}
				break loop
			}

		case rep := <-replyCh:
			if inFlight > 0 {
				inFlight--
			}
			if err := writeHostResponse(rep); err != nil {
				pipeErr = err
				break loop
			}

		case reason := <-hookStopCh:
			hookStopped = true
			hookReason = reason
			break loop

		case <-timeoutCh:
			timedOut = true
			break loop

		case <-outerTurnCtx.Done():
			outerCanceled = true
			break loop
		}
	}

	// Settlement fence: immediately cancel all in-flight host calls and close
	// the loop signal so host-call goroutines cannot block on replyCh.
	cancelledInFlight := snapshotInFlightLabels()
	close(loopDone)
	timer.Stop()
	cellCancel()

	// If the worker has not yet sent cell_done (timeout, cancel, hookStop),
	// send cancel_cell and drain up to CancelDrainTimeout; discard the worker
	// if it does not settle cleanly.
	discardWorker := false
	var cancelWriteDone chan struct{}
	if !gotCellDone && pipeErr == nil {
		reason := "canceled"
		if timedOut {
			reason = "timeout"
		} else if hookStopped {
			reason = "hook_stopped"
		}
		if cancelFrame, err := codemodewire.NewFrame(codemodewire.FrameCancelCell, epoch, cellGen, evalReqID, codemodewire.CancelCellPayload{Reason: reason}); err == nil {
			cancelWriteDone = make(chan struct{})
			go func() {
				defer close(cancelWriteDone)
				_ = req.Lease.WriteFrame(cancelFrame)
			}()
		}
		drainTimer := clk.NewTimer(limits.CancelDrainTimeout)
	drain:
		for {
			select {
			case fr := <-frameCh:
				if fr.err != nil {
					discardWorker = true
					break drain
				}
				if fr.frame.Type == codemodewire.FrameCellDone && fr.frame.WorkerEpoch == epoch && fr.frame.CellGen == cellGen {
					_ = codemodewire.DecodePayload(fr.frame, &donePayload)
					gotCellDone = true
					break drain
				}
			case <-drainTimer.C():
				discardWorker = true
				break drain
			}
		}
		drainTimer.Stop()
	}

	// Stop accepting frames from the reader goroutine before discarding so a
	// full frameCh can never deadlock the reader during teardown.
	close(stopRead)

	if pipeErr != nil {
		discardWorker = true
	}
	if req.Lease.RSSKilled() {
		discardWorker = true
	}
	if privateTainted.Load() {
		discardWorker = true
	}
	if !gotCellDone {
		discardWorker = true
	}

	// Unblock reader goroutine (stdout) and any blocked cancel_cell write (stdin)
	// by discarding the worker before joining.
	if discardWorker {
		req.Lease.Discard()
	}

	// Join every goroutine before returning (Review Focus #2 zero-leak fence).
	if cancelWriteDone != nil {
		<-cancelWriteDone
	}
	closeAllBlobStreams(context.Canceled)
	hostCallWG.Wait()
	<-readerDone

	// Build result status and checkpoint staging.
	durMS := max(clk.Now().Sub(startTime).Milliseconds(), 0)
	res.DurationMS = durMS
	res.DiscardWorker = discardWorker
	res.PrivateTainted = privateTainted.Load()
	res.HookStopped = hookStopped
	res.HookStopReason = hookReason
	res.OutputCappedAtIngress = outputCapped

	stateMu.Lock()
	res.ForwardedMedia = chosenMedia
	res.SettledJobs = slices.Clone(settledJobs)
	res.LaunchedHandles = slices.Clone(launchedHandles)
	res.Evidence.Phases = slices.Clone(phases)
	res.Evidence.ToolCalls = slices.Clone(toolCalls)
	res.Evidence.LLMCalls = slices.Clone(llmCalls)
	res.Evidence.AgentCalls = slices.Clone(agentCalls)
	stateMu.Unlock()

	finalTimeoutMS := int(effectiveTimeoutMS.Load())
	switch {
	case timedOut:
		res.OK = false
		res.Status = "timeout"
		res.ErrorCode = "timeout"
		res.ErrorMessage = fmt.Sprintf("code cell timed out after %d ms", finalTimeoutMS)
	case outerCanceled:
		res.OK = false
		res.Status = "canceled"
		res.ErrorCode = "canceled"
		if err := outerTurnCtx.Err(); err != nil {
			res.ErrorMessage = err.Error()
		} else {
			res.ErrorMessage = "code cell canceled"
		}
	case hookStopped:
		res.OK = false
		res.Status = "canceled"
		res.ErrorCode = "hook_stopped"
		if hookReason != "" {
			res.ErrorMessage = hookReason
		} else {
			res.ErrorMessage = "post-tool hook requested stop"
		}
	case pipeErr != nil:
		res.OK = false
		res.Status = "error"
		res.ErrorCode = classifyLeaseError(pipeErr)
		res.ErrorMessage = pipeErr.Error()
		if stderrTail := strings.TrimSpace(req.Lease.StderrTail()); stderrTail != "" {
			res.ErrorMessage += "\nworker stderr:\n" + stderrTail
		}
	case !donePayload.OK:
		res.OK = false
		res.Status = "error"
		res.ErrorCode = donePayload.ErrorCode
		if res.ErrorCode == "" {
			res.ErrorCode = codemodewire.ErrCodeRuntime
		}
		res.ErrorMessage = donePayload.Error
		if res.ErrorMessage == "" {
			res.ErrorMessage = "code cell failed"
		}
	default:
		res.OK = true
		res.Status = "completed"
	}

	if !res.OK {
		res.ErrorMessage = FormatCellError(CellErrorContext{
			Code:              req.Code,
			ErrorCode:         res.ErrorCode,
			ErrorMessage:      res.ErrorMessage,
			TimeoutMS:         finalTimeoutMS,
			Budget:            req.Budget,
			CancelledInFlight: cancelledInFlight,
		})
	}

	// Stage immutable workspace generation only on clean non-tainted success.
	var checkpointWarning string
	if res.OK && !res.PrivateTainted && !req.SkipSnapshot && req.Workspace != nil && len(donePayload.WorkspaceSnapshot) > 0 {
		if blobUploadErr != nil {
			checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", blobUploadErr)
		} else {
			var hashes []string
			missingBlob := false
			for _, workerID := range donePayload.BlobIDs {
				hash, ok := completedBlobs[workerID]
				if !ok {
					missingBlob = true
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: missing uploaded blob %q]", workerID)
					break
				}
				hashes = append(hashes, hash)
			}
			if !missingBlob {
				rewritten, err := rewriteSnapshotBlobIDs(donePayload.WorkspaceSnapshot, completedBlobs)
				if err != nil {
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", err)
				} else if genID, err := req.Workspace.StageGeneration(rewritten, hashes); err != nil {
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", err)
				} else {
					res.WorkspaceGenID = genID
				}
			}
		}
	} else if donePayload.CheckpointError != "" {
		checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %s]", donePayload.CheckpointError)
	}

	// Assemble full cell output and project within max_output_tokens.
	rawOutput := buildRawCellOutput(outputBuf.String(), donePayload, res, outputCapped, checkpointWarning, limits.MaxUncompressedOutputBytes)
	res.FullOutput = rawOutput
	projected, retainedRef, retentionFailed := projectCellOutput(rawOutput, maxOutputTokens, req.MaxOutputChars, req.Host.RetainArtifact)
	res.RetainedArtifactRef = retainedRef
	res.RetentionFailed = retentionFailed

	manifestText := FormatWorkspaceManifest(donePayload.Manifest, ManifestMaxChars)
	res.WorkspaceManifest = manifestText
	if manifestText != "" {
		if projected != "" && !strings.HasSuffix(projected, "\n") {
			projected += "\n"
		}
		projected += manifestText
	}
	res.Output = projected

	res.Evidence.DurationMS = durMS
	res.Evidence.Status = res.Status
	res.Evidence.WorkspaceGenID = res.WorkspaceGenID
	res.Evidence.WorkspaceManifest = manifestText
	return res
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

func buildRawCellOutput(streamed string, done codemodewire.CellDonePayload, res CellResult, capped bool, checkpointWarning string, maxBytes int64) string {
	var parts []string
	if streamed != "" {
		parts = append(parts, streamed)
	}
	if capped {
		parts = append(parts, "[cell output capped at 8 MiB ingress limit; excess output dropped]")
	}
	if res.OK {
		if len(done.Result) > 0 {
			parts = append(parts, string(done.Result))
		} else if done.ResultText != "" && done.ResultText != "undefined" {
			parts = append(parts, done.ResultText)
		}
	} else if res.ErrorMessage != "" {
		parts = append(parts, res.ErrorMessage)
	}
	if !res.OK && len(res.LaunchedHandles) > 0 {
		parts = append(parts, "[launched_handles] "+strings.Join(res.LaunchedHandles, ", "))
	}
	if checkpointWarning != "" {
		parts = append(parts, checkpointWarning)
	}
	out := strings.Join(parts, "\n")
	if maxBytes > 0 && int64(len(out)) > maxBytes {
		// Trim the streamed body prefix so footer notices/markers stay intact
		// while total retained output stays strictly <= maxBytes.
		const marker = "\n[cell output capped at 8 MiB ingress limit; excess output dropped]"
		trailer := ""
		if len(parts) > 1 {
			trailer = "\n" + strings.Join(parts[1:], "\n")
		}
		if trailer == "" {
			trailer = marker
		}
		bodyBudget := max(int(maxBytes)-len(trailer), 0)
		body := runetrim.Cut(streamed, bodyBudget)
		out = body + trailer
	}
	return out
}

func projectCellOutput(raw string, maxTokens, maxCharsCap int, retain func([]byte) (string, error)) (projected, artifactRef string, retentionFailed bool) {
	if maxTokens <= 0 {
		maxTokens = DefaultOutputTokens
	}
	maxChars := maxTokens * 4
	if maxCharsCap > 0 && maxCharsCap < maxChars {
		maxChars = maxCharsCap
	}
	if len(raw) <= maxChars {
		return raw, "", false
	}

	var retentionNote string
	if retain != nil {
		ref, err := retain([]byte(raw))
		if err != nil {
			retentionFailed = true
			retentionNote = fmt.Sprintf("[retention_failed: %v]", err)
		} else if ref != "" {
			artifactRef = ref
			retentionNote = fmt.Sprintf("[full output retained: %s]", ref)
		}
	}

	noticeReserve := len(retentionNote) + 128
	bodyBudget := max(maxChars-noticeReserve, 256)
	headLen := (bodyBudget * 6) / 10
	tailLen := bodyBudget - headLen
	if headLen+tailLen >= len(raw) {
		return raw, artifactRef, retentionFailed
	}

	head := runetrim.Cut(raw, headLen)
	tail := string(runetrim.TrimLeadingPartial([]byte(raw[len(raw)-tailLen:])))
	omitted := max(len(raw)-len(tail)-len(head), 0)

	var b strings.Builder
	b.WriteString(head)
	fmt.Fprintf(&b, "\n... [%d bytes omitted] ...\n", omitted)
	if retentionNote != "" {
		b.WriteString(retentionNote)
		b.WriteByte('\n')
	}
	b.WriteString(tail)
	return b.String(), artifactRef, retentionFailed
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
				prev = prev[:40] + "..."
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
	raw, err := json.Marshal(val)
	if err != nil {
		return codemodewire.HostResponsePayload{
			OK:    false,
			Error: &codemodewire.HostError{Name: "HostError", Code: "marshal_error", Message: err.Error()},
		}
	}
	return codemodewire.HostResponsePayload{OK: true, Result: raw}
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

func classifyLLMErrorResponse(err error, rawReply string) codemodewire.HostResponsePayload {
	if errors.Is(err, ErrBudgetExceeded) {
		return limitErrorResponse("budget_exceeded", err.Error())
	}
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
		}
	}
	code := "llm_error"
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		code = "canceled"
	}
	return toolErrorResponse("llm.query", code, err.Error(), nil, "")
}

func classifyAgentErrorResponse(op string, err error) codemodewire.HostResponsePayload {
	if errors.Is(err, ErrBudgetExceeded) {
		return limitErrorResponse("budget_exceeded", err.Error())
	}
	if sv, ok := errors.AsType[*singlecall.SchemaValidationError](err); ok {
		msg, structured := EnrichSchemaValidationError(sv, "")
		return codemodewire.HostResponsePayload{
			OK: false,
			Error: &codemodewire.HostError{
				Name:              "SchemaValidationError",
				Code:              sv.Stage,
				Message:           msg,
				StructuredContent: structured,
			},
		}
	}
	if errors.Is(err, ErrAgentsUnavailable) {
		return toolErrorResponse(op, "unavailable", err.Error(), nil, "")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return toolErrorResponse(op, "canceled", err.Error(), nil, "")
	}
	return toolErrorResponse(op, "agent_error", err.Error(), nil, "")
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

func buildCodeLLMRecord(queryID, intent, phase string, res BridgeLLMResult) schema.CodeLLMCallRecord {
	status := "ok"
	errMsg := ""
	if res.Err != nil {
		errMsg = res.Err.Error()
		switch {
		case errors.Is(res.Err, context.Canceled):
			status = "canceled"
		default:
			if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); ok {
				status = "schema_error"
			} else {
				status = "error"
			}
		}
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
		Status:         status,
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
