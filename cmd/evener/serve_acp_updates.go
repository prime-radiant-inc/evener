package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// One pending call can delay later history until its input is known. Limit
// both the number of undrained boundaries and the size of each observation.
const (
	acpItemBytes    = 256 << 10
	acpPendingCalls = 128
	acpPendingRows  = 3 * acpPendingCalls
)

var errACPItemLimit = errors.New("ACP observation exceeds item limit")

// errACPObservedActivityLimit is the sentinel a run crosses when a child emits
// more distinct tool calls than a run may observe. It is distinct from the
// item-size limit so the owner can settle the run as cancelled rather than
// failed.
var errACPObservedActivityLimit = errors.New("ACP observed activity exceeds the per-run call limit")

// acpObservedActivityLimit is the most distinct tool calls one delegated
// child's run may announce. The 65th call breaches it.
const acpObservedActivityLimit = 64

// acpBreach is the typed bound one run crossed. Once it is set the run's
// observation is frozen: no later update may change what the store will see.
type acpBreach uint8

const (
	breachNone acpBreach = iota
	breachObservedActivity
	breachItemLimit
)

type acpObservedRow struct {
	turn   schema.Turn
	result *schema.Turn
	ready  bool
}

type acpObservedCall struct {
	row              *acpObservedRow
	name, title      string
	input, rawOutput json.RawMessage
	content          string
	rawPreview       string // Nonempty when rawOutput was too large to retain.
}

// acpTrailingCapBytes is the most trailing assistant text one run report keeps.
const acpTrailingCapBytes = 256 << 10

// acpTrailingText captures the assistant text a run leaves behind: the final
// report a delegate_read answers. A fresh tool call marks a new report, so the
// capture resets on a new ToolCall id and on a tracked ToolCallUpdate; duplicate
// and unknown ids never touch it. The text accumulates across MessageIds and is
// capped on a UTF-8 rune boundary.
type acpTrailingText struct {
	mu        sync.Mutex
	text      strings.Builder
	truncated bool
	frozen    bool
	seen      map[string]struct{}
}

func newACPTrailingText() *acpTrailingText {
	return &acpTrailingText{seen: map[string]struct{}{}}
}

// Apply folds one session update into the trailing capture.
func (t *acpTrailingText) Apply(u acp.SessionUpdate) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.frozen {
		return
	}
	switch {
	case u.AgentMessageChunk != nil:
		if delta := visibleACPText(u.AgentMessageChunk.Content); delta != "" {
			t.appendLocked(delta)
		}
	case u.ToolCall != nil:
		id := string(u.ToolCall.ToolCallId)
		if id == "" {
			return
		}
		if _, seen := t.seen[id]; seen {
			return
		}
		t.seen[id] = struct{}{}
		t.resetLocked()
	case u.ToolCallUpdate != nil:
		id := string(u.ToolCallUpdate.ToolCallId)
		if id == "" {
			return
		}
		if _, seen := t.seen[id]; !seen {
			return
		}
		t.resetLocked()
	}
}

// Freeze seals the capture at settlement; later updates are ignored.
func (t *acpTrailingText) Freeze() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.frozen = true
}

// Result answers the captured report and whether the cap truncated it.
func (t *acpTrailingText) Result() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.text.String(), t.truncated
}

func (t *acpTrailingText) resetLocked() {
	t.text.Reset()
	t.truncated = false
}

func (t *acpTrailingText) appendLocked(delta string) {
	if t.truncated {
		return
	}
	remain := acpTrailingCapBytes - t.text.Len()
	if len(delta) <= remain {
		t.text.WriteString(delta)
		return
	}
	t.text.WriteString(acpTextPrefix(delta, remain))
	t.truncated = true
}

// acpUpdates tracks one serialized prompt. Calls may finish out of order;
// the row queue preserves where each call appeared, including intervening text.
type acpUpdates struct {
	mu         sync.Mutex
	turnID     string
	emit       func(events.SessionEvent)
	appendTurn func(string, schema.Turn) error
	// Keep only a fixed-size key after completion to ignore duplicate starts.
	calls     map[[sha256.Size]byte]*acpObservedCall
	heldCalls int
	rows      []*acpObservedRow
	text      strings.Builder
	textRound string
	messageID acp.MessageId
	writeErr  error
	// breached is the bound that ended this run's observation. A breach is
	// terminal for the capture: later updates are dropped, while the rows
	// captured before it still reach the store through Flush.
	breached      acpBreach
	observedCall  int
	observedMax   int
	unwrapTool    func(name string, rawInput json.RawMessage) (string, json.RawMessage, bool)
	takeToolState func(callID, toolName string) json.RawMessage
}

func newACPUpdates(turnID string, emit func(events.SessionEvent), appendTurn func(string, schema.Turn) error) *acpUpdates {
	return &acpUpdates{turnID: turnID, emit: emit, appendTurn: appendTurn, calls: make(map[[sha256.Size]byte]*acpObservedCall)}
}

// setToolUnwrapper installs an optional translator that unwraps a harness's
// MCP proxy tool call into its canonical Evener tool name and argument JSON
// before emitting events and recording transcript turns.
func (p *acpUpdates) setToolUnwrapper(fn func(name string, rawInput json.RawMessage) (string, json.RawMessage, bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unwrapTool = fn
}

// setToolStateLookup installs an optional callback that supplies structured
// Evener ToolState captured during full-mode MCP execution so terminal
// unwrapped tool calls preserve native diff, exit-code, job, and ask cards.
func (p *acpUpdates) setToolStateLookup(fn func(callID, toolName string) json.RawMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.takeToolState = fn
}

// limitObservedActivity pins the distinct-call ceiling this run may observe.
// The default is no ceiling: the observed-activity bound belongs to delegated
// child runs alone, which pin their own smaller bound.
func (p *acpUpdates) limitObservedActivity(limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observedMax = limit
}

// breachKind names the bound this run crossed, or breachNone.
func (p *acpUpdates) breachKind() acpBreach {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.breached
}

// latch records the crossed bound and answers the sentinel its caller needs to
// classify the ending.
func (p *acpUpdates) latch(kind acpBreach) error {
	p.breached = kind
	if kind == breachObservedActivity {
		return errACPObservedActivityLimit
	}
	return errACPItemLimit
}

func (p *acpUpdates) startRound() string {
	id := identifier.MustNewRoundID()
	p.emit(events.New(events.RoundStartedData{RoundID: id}))
	return id
}

func (p *acpUpdates) row(round string, kind schema.TurnKind, msg llm.Message) *acpObservedRow {
	r := &acpObservedRow{turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: p.turnID, RoundID: round, Kind: kind, Timestamp: time.Now().UTC(), Message: msg}}
	p.rows = append(p.rows, r)
	return r
}

func (p *acpUpdates) sealText() {
	if p.textRound != "" {
		p.emit(events.New(events.AssistantTextEndData{Text: p.text.String()}))
		r := p.row(p.textRound, schema.TurnAssistant, llm.Assistant(p.text.String()))
		r.ready = true
		p.text.Reset()
		p.textRound, p.messageID = "", ""
	}
}

func visibleACPText(block acp.ContentBlock) string {
	t := block.Text
	if t == nil || (t.Annotations != nil && len(t.Annotations.Audience) > 0 && !slices.Contains(t.Annotations.Audience, acp.RoleUser)) {
		return ""
	}
	return t.Text
}

func acpTextPrefix(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func acpDisplayText(s string) string {
	if len(s) <= acpItemBytes {
		return s
	}
	return acpTextPrefix(s, acpItemBytes-len("…")) + "…"
}

func (p *acpUpdates) Apply(u acp.SessionUpdate) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.writeErr != nil {
		return p.writeErr
	}
	if p.breached != breachNone {
		return nil
	}
	switch {
	case u.AgentMessageChunk != nil:
		delta := visibleACPText(u.AgentMessageChunk.Content)
		if delta == "" {
			return nil
		}
		id := p.messageID
		if next := u.AgentMessageChunk.MessageId; next != nil {
			id = *next
			if len(id) > acpItemBytes {
				return p.latch(breachItemLimit)
			}
			if p.messageID != "" && id != p.messageID {
				p.sealText()
				if err := p.drain(); err != nil {
					return err
				}
			}
		}
		for delta != "" {
			if p.textRound == "" {
				if len(p.rows) >= acpPendingRows {
					return p.latch(breachItemLimit)
				}
				p.textRound = p.startRound()
				p.emit(events.New(events.AssistantTextStartData{}))
			}
			p.messageID = id
			part := acpTextPrefix(delta, acpItemBytes-p.text.Len())
			if part != "" {
				p.text.WriteString(part)
				p.emit(events.New(events.AssistantTextDeltaData{Delta: part}))
				delta = delta[len(part):]
			}
			if delta != "" {
				p.sealText()
				if err := p.drain(); err != nil {
					return err
				}
			}
		}
	case u.ToolCall != nil:
		s := u.ToolCall
		key := sha256.Sum256([]byte(s.ToolCallId))
		if _, exists := p.calls[key]; exists || s.ToolCallId == "" {
			return nil
		}
		if p.heldCalls >= acpPendingCalls || len(s.ToolCallId) > acpItemBytes {
			return p.latch(breachItemLimit)
		}
		p.observedCall++
		if p.observedMax > 0 && p.observedCall > p.observedMax {
			return p.latch(breachObservedActivity)
		}
		patch := acp.SessionToolCallUpdate{
			ToolCallId: s.ToolCallId, Name: acp.PatchFromPtr(s.Name), Title: acp.PatchSet(s.Title),
			RawInput: acp.PatchSet(s.RawInput), RawOutput: acp.PatchSet(s.RawOutput),
			Content: acp.PatchSet(s.Content), Status: acp.PatchSet(s.Status),
		}
		return p.updateTool(key, &patch, &acpObservedCall{})
	case u.ToolCallUpdate != nil:
		patch := u.ToolCallUpdate
		key := sha256.Sum256([]byte(patch.ToolCallId))
		if call := p.calls[key]; call != nil {
			return p.updateTool(key, patch, call)
		}
	}
	return nil
}

// ACP updates replace fields. In particular, output is a snapshot, not a
// delta; emitting each version as appended output would concatenate revisions.
func patchedACPValue[T any](patch acp.Patch[T], current T) T {
	if v, ok := patch.Value(); ok {
		return v
	}
	return current
}

func (p *acpUpdates) updateTool(key [sha256.Size]byte, u *acp.SessionToolCallUpdate, c *acpObservedCall) error {
	name := acpDisplayText(patchedACPValue(u.Name, c.name))
	title := acpDisplayText(patchedACPValue(u.Title, c.title))
	input := patchedACPValue(u.RawInput, c.input)
	if len(input) > acpItemBytes {
		input = json.RawMessage(`"[ACP tool input omitted: exceeds observation limit]"`)
	}
	raw := c.rawOutput
	if v, set := u.RawOutput.Value(); set {
		c.rawPreview = ""
		raw = v
		if len(v) > acpItemBytes {
			c.rawPreview = "[ACP raw tool output omitted: exceeds observation limit]"
			if preview, truncated := activitybound.ReportPreview(v); truncated {
				c.rawPreview = preview
			}
			raw = nil
		}
	}
	content := c.content
	if blocks, set := u.Content.Value(); set {
		var b strings.Builder
		truncated := false
		for _, block := range blocks {
			if block.Content == nil {
				continue
			}
			text := visibleACPText(block.Content.Content)
			if text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			if len(text) > acpItemBytes-b.Len() {
				b.WriteString(acpTextPrefix(text, max(0, acpItemBytes-b.Len())))
				truncated = true
				break
			}
			b.WriteString(text)
		}
		content = b.String()
		if truncated {
			content = acpTextPrefix(content, acpItemBytes-len("…")) + "…"
		}
	}
	id := string(u.ToolCallId)
	announce := c.row == nil || name != c.name || title != c.title || !bytes.Equal(input, c.input)
	if c.row == nil {
		p.sealText()
		if err := p.drain(); err != nil {
			return err
		}
		if len(p.rows) >= acpPendingRows {
			return p.latch(breachItemLimit)
		}
		msg := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id}}}}
		c.row = p.row(p.startRound(), schema.TurnAssistant, msg)
		p.calls[key] = c
		p.heldCalls++
	}
	c.name, c.title, c.input, c.rawOutput, c.content = name, title, input, raw, content
	displayName := name
	displayInput := input
	unwrapped := false
	if p.unwrapTool != nil {
		// Name is authoritative when populated; fall back to Title only when
		// Name is absent (as pi-acp sends on mcp__evener__* tool updates).
		candidate := name
		if candidate == "" {
			candidate = title
		}
		if unwrappedName, unwrappedInput, ok := p.unwrapTool(candidate, input); ok {
			unwrapped = true
			displayName = acpDisplayText(unwrappedName)
			displayInput = unwrappedInput
			if len(displayInput) > acpItemBytes {
				displayInput = json.RawMessage(`"[ACP tool input omitted: exceeds observation limit]"`)
			}
		}
	}
	if displayName == "" {
		displayName = title
	}
	// Evener's native communicate tool has special transcript semantics. A
	// vendor's homonym is an ordinary observed tool call, never an answer.
	if displayName == "communicate" {
		displayName = "acp:communicate"
	}
	tool := c.row.turn.Message.Content[0].ToolCall
	tool.Name, tool.Arguments = displayName, displayInput
	status, _ := u.Status.Value()
	terminal := status == acp.ToolCallStatusFailed || status == acp.ToolCallStatusCompleted
	if !announce && !terminal {
		return nil
	}
	args := string(displayInput)
	if announce {
		start := events.New(events.ToolCallStartData{CallID: id, ToolName: displayName, Description: title, ArgumentsJSON: args})
		start.Timestamp = c.row.turn.Timestamp
		p.emit(start)
	}
	if !terminal {
		return nil
	}
	p.sealText()
	output := content
	if len(raw) > 0 && output == "" {
		if json.Unmarshal(raw, &output) != nil {
			output = string(raw)
		}
	}
	failed := status == acp.ToolCallStatusFailed
	observed := map[string]any{
		"status": status, "name": c.name, "title": title, "rawOutput": raw,
	}
	if c.rawPreview != "" {
		observed["rawOutputOmitted"] = true
		if output == "" {
			output = c.rawPreview
		}
	}
	stateMap := map[string]any{"acp": observed}
	if unwrapped && p.takeToolState != nil {
		if extra := p.takeToolState(id, displayName); len(extra) > 0 {
			var fields map[string]any
			if json.Unmarshal(extra, &fields) == nil {
				for k, v := range fields {
					if k != "acp" {
						stateMap[k] = v
					}
				}
			}
		}
	}
	state, err := json.Marshal(stateMap)
	if err != nil {
		return err
	}
	end := events.ToolCallEndData{CallID: id, ToolName: displayName, ArgumentsJSON: args, Output: output, ToolState: state}
	if failed {
		end.Error = output
		if end.Error == "" {
			end.Error = string(status)
		}
	}
	p.emit(events.New(end))
	msg := llm.ToolResultNamed(id, displayName, output, failed)
	msg.Content[0].ToolResult.ToolState = state
	// Native history settles calls against the latest announcing entry.
	// Store the pair together, keeping both observation timestamps even when
	// another call finished first. The live end event follows vendor order.
	c.row.result = &schema.Turn{Format: schema.TurnFormatIdentity, TurnID: p.turnID, RoundID: c.row.turn.RoundID, Kind: schema.TurnToolResults, Timestamp: time.Now().UTC(), Message: msg}
	c.row.ready = true
	p.calls[key] = nil
	return p.drain()
}

func (p *acpUpdates) drain() error {
	for len(p.rows) > 0 && p.rows[0].ready && p.writeErr == nil {
		r := p.rows[0]
		if p.writeErr = p.appendTurn(p.turnID, r.turn); p.writeErr != nil {
			break
		}
		if r.result != nil {
			if p.writeErr = p.appendTurn(p.turnID, *r.result); p.writeErr != nil {
				break
			}
			p.heldCalls--
		}
		p.emit(events.New(events.RoundEndedData{RoundID: r.turn.RoundID}))
		p.rows[0] = nil
		if len(p.rows) == 1 {
			p.rows = p.rows[:0]
		} else {
			p.rows = p.rows[1:]
		}
	}
	return p.writeErr
}

// Flush records partial prose and uncompleted calls on every terminal path.
// A missing terminal tool status is never evidence for a tool result.
func (p *acpUpdates) Flush() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sealText()
	for id, c := range p.calls {
		if c != nil {
			c.row.ready = true
			p.heldCalls--
			p.calls[id] = nil
		}
	}
	return p.drain()
}
