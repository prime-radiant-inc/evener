package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// One pending call can delay later history until its input is known. Limit
// both the number of such boundaries per execution and the size of each item.
const (
	acpItemBytes    = 256 << 10
	acpCallsPerTurn = 128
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
}

// acpUpdates tracks one serialized prompt. Calls may finish out of order;
// the row queue preserves where each call appeared, including intervening text.
type acpUpdates struct {
	turnID     string
	emit       func(events.SessionEvent)
	appendTurn func(string, schema.Turn) error
	calls      map[acp.ToolCallId]*acpObservedCall
	rows       []*acpObservedRow
	text       strings.Builder
	textRound  string
	messageID  acp.MessageId
	writeErr   error
}

func newACPUpdates(turnID string, emit func(events.SessionEvent), appendTurn func(string, schema.Turn) error) *acpUpdates {
	return &acpUpdates{turnID: turnID, emit: emit, appendTurn: appendTurn, calls: make(map[acp.ToolCallId]*acpObservedCall)}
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
		if id := u.AgentMessageChunk.MessageId; id != nil {
			if len(*id) > acpItemBytes || len(p.rows) >= 3*acpCallsPerTurn {
				return errACPItemLimit
			}
			if p.messageID != "" && *id != p.messageID {
				p.sealText()
				if err := p.drain(); err != nil {
					return err
				}
			}
			p.messageID = *id
		}
		if len(delta) > acpItemBytes-p.text.Len() {
			return errACPItemLimit
		}
		if p.textRound == "" {
			p.textRound = p.startRound()
			p.emit(events.New(events.AssistantTextStartData{}))
		}
		p.text.WriteString(delta)
		p.emit(events.New(events.AssistantTextDeltaData{Delta: delta}))
	case u.ToolCall != nil:
		s := u.ToolCall
		if _, exists := p.calls[s.ToolCallId]; exists || s.ToolCallId == "" {
			return nil
		}
		if len(p.calls) >= acpCallsPerTurn || len(s.ToolCallId) > acpItemBytes {
			return errACPItemLimit
		}
		patch := acp.SessionToolCallUpdate{
			ToolCallId: s.ToolCallId, Name: acp.PatchFromPtr(s.Name), Title: acp.PatchSet(s.Title),
			RawInput: acp.PatchSet(s.RawInput), RawOutput: acp.PatchSet(s.RawOutput),
			Content: acp.PatchSet(s.Content), Status: acp.PatchSet(s.Status),
		}
		return p.updateTool(&patch, &acpObservedCall{})
	case u.ToolCallUpdate != nil:
		patch := u.ToolCallUpdate
		if call := p.calls[patch.ToolCallId]; call != nil {
			return p.updateTool(patch, call)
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

func (p *acpUpdates) updateTool(u *acp.SessionToolCallUpdate, c *acpObservedCall) error {
	name := patchedACPValue(u.Name, c.name)
	title := patchedACPValue(u.Title, c.title)
	input := patchedACPValue(u.RawInput, c.input)
	raw := patchedACPValue(u.RawOutput, c.rawOutput)
	if len(name)+len(title)+len(input)+len(raw) > acpItemBytes {
		return errACPItemLimit
	}
	content := c.content
	if blocks, set := u.Content.Value(); set {
		var b strings.Builder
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
				return errACPItemLimit
			}
			b.WriteString(text)
		}
		content = b.String()
	}
	id := string(u.ToolCallId)
	announce := c.row == nil || name != c.name || title != c.title || !bytes.Equal(input, c.input)
	if c.row == nil {
		p.sealText()
		if err := p.drain(); err != nil {
			return err
		}
		msg := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id}}}}
		c.row = p.row(p.startRound(), schema.TurnAssistant, msg)
		p.calls[u.ToolCallId] = c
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
	if announce {
		start := events.New(events.ToolCallStartData{CallID: id, ToolName: name, Description: title, ArgumentsJSON: string(input)})
		start.Timestamp = c.row.turn.Timestamp
		p.emit(start)
	}
	status, _ := u.Status.Value()
	if status != acp.ToolCallStatusFailed && status != acp.ToolCallStatusCompleted {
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
	state, err := json.Marshal(map[string]any{"acp": map[string]any{
		"status": status, "name": c.name, "title": title, "rawOutput": raw,
	}})
	if err != nil {
		return err
	}
	end := events.ToolCallEndData{CallID: id, ToolName: name, ArgumentsJSON: string(input), Output: output, ToolState: state}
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
	p.calls[u.ToolCallId] = nil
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
		}
		p.emit(events.New(events.RoundEndedData{RoundID: r.turn.RoundID}))
		p.rows[0] = nil
		p.rows = p.rows[1:]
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
			p.calls[id] = nil
		}
	}
	return p.drain()
}
