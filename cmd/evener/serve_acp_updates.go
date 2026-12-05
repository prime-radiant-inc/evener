package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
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

// acpUpdates tracks one serialized prompt. Calls may finish out of order;
// the row queue preserves where each call appeared, including intervening text.
type acpUpdates struct {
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
}

func newACPUpdates(turnID string, emit func(events.SessionEvent), appendTurn func(string, schema.Turn) error) *acpUpdates {
	return &acpUpdates{turnID: turnID, emit: emit, appendTurn: appendTurn, calls: make(map[[sha256.Size]byte]*acpObservedCall)}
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
	if p.writeErr != nil {
		return p.writeErr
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
				return errACPItemLimit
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
					return errACPItemLimit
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
			return errACPItemLimit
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
			return errACPItemLimit
		}
		msg := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id}}}}
		c.row = p.row(p.startRound(), schema.TurnAssistant, msg)
		p.calls[key] = c
		p.heldCalls++
	}
	c.name, c.title, c.input, c.rawOutput, c.content = name, title, input, raw, content
	if name == "" {
		name = title
	}
	// Evener's native communicate tool has special transcript semantics. A
	// vendor's homonym is an ordinary observed tool call, never an answer.
	if name == "communicate" {
		name = "acp:communicate"
	}
	tool := c.row.turn.Message.Content[0].ToolCall
	tool.Name, tool.Arguments = name, input
	status, _ := u.Status.Value()
	terminal := status == acp.ToolCallStatusFailed || status == acp.ToolCallStatusCompleted
	if !announce && !terminal {
		return nil
	}
	args := string(input)
	if announce {
		start := events.New(events.ToolCallStartData{CallID: id, ToolName: name, Description: title, ArgumentsJSON: args})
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
	state, err := json.Marshal(map[string]any{"acp": observed})
	if err != nil {
		return err
	}
	end := events.ToolCallEndData{CallID: id, ToolName: name, ArgumentsJSON: args, Output: output, ToolState: state}
	if failed {
		end.Error = output
		if end.Error == "" {
			end.Error = string(status)
		}
	}
	p.emit(events.New(end))
	msg := llm.ToolResultNamed(id, name, output, failed)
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
