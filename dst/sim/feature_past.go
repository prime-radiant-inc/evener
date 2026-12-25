//go:build dst

package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"primeradiant.com/evener/identifier"
)

// Conversations that older versions of the program saved before this one was
// installed. They have never run under the version at hand: no index, no
// journal of the clients' messages, and records without what was added since.

// Shapes of saved conversations, oldest first. Each writes everything that
// the ones before it do, unless said otherwise.
const (
	shapeText   = iota // answers are plain text and every tool result has an entry of its own
	shapeSpeak         // answers are calls of the communicate tool with the arguments of its first form
	shapeStable        // user messages have a stable name, the tool its present arguments, and the injected parts of an entry are flagged
	shapeTurns         // every entry names its turn, and the end of a turn is an entry
	shapes
)

// How the old program ended.
const (
	endDone   = iota // at rest
	endAsked         // the last message has no answer yet
	endCalled        // a tool was running
	endTorn          // while it wrote the last line
	ends
)

func init() {
	Register(&Feature{
		Name: "past",
		Begin: func(g *generator, s *Step) int64 {
			r := g.r
			if r.one(35) {
				return 0
			}
			var said []string
			for range r.pickInt(1, 2, 3, 5, 40) {
				g.marker++
				said = append(said, fmt.Sprintf("m%d%s [say]", g.marker, r.pick("", " [run 20]", " [many 3 10]", " [x3 run 10]", " [job 50]")))
			}
			at := g.at
			g.at = 0
			g.p.Steps = append(g.p.Steps, Step{Do: "found", Chat: s.Chat, Text: strings.Join(said, " | "), N: r.n(shapes), For: int64(r.n(ends))})
			g.at = at
			g.add(Step{Do: "open", On: s.On, Chat: s.Chat})
			g.gap()
			s.Do = "send"
			return 0
		},
		Setup: func(r *Runner) error {
			for _, s := range r.Plan.Steps {
				if s.Do == "found" {
					if err := r.foundChat(s); err != nil {
						return err
					}
				}
			}
			return nil
		},
		Ready: func(r *Runner) {
			for _, c := range r.chats() {
				if data, err := os.ReadFile(c.File); err == nil {
					r.files.wrote(c.File, data)
				}
			}
		},
		Do: map[string]func(r *Runner, c *Client, s Step){
			"found": func(*Runner, *Client, Step) {}, // there since before the start
		},
	})
}

// oldBook writes a conversation the way an older version did.
type oldBook struct {
	shape int
	id    string
	at    time.Time
	lines []string
	seq   int
	turns int
	fresh bool // the next entry is the first of its turn
}

func (b *oldBook) line(v any) {
	j, _ := json.Marshal(v)
	b.lines = append(b.lines, string(j))
}

// entry adds one entry whose message has these parts.
func (b *oldBook) entry(kind, role string, content []any, more map[string]any) {
	b.at = b.at.Add(150 * time.Millisecond)
	turn := map[string]any{"kind": kind, "message": map[string]any{"role": role, "content": content}, "timestamp": b.at, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}}
	e := map[string]any{"kind": "entry", "seq": b.seq, "turn": turn}
	if b.shape >= shapeStable {
		e["machinery_flagged"] = true
	}
	if b.shape >= shapeTurns {
		turn["format"], turn["turn_id"], turn["model"] = 1, b.turn(), "sim-1"
		if b.fresh {
			turn["turn_kind"] = "execution"
			b.fresh = false
		}
	}
	for k, v := range more {
		turn[k] = v
	}
	b.seq++
	b.line(e)
}

func (b *oldBook) turn() string { return fmt.Sprintf("turn_m%d", b.turns) }

func textPart(s string) any { return map[string]any{"kind": "text", "text": s} }

func callPart(id, name string, args map[string]any) any {
	return map[string]any{"kind": "tool_call", "tool_call": map[string]any{"id": id, "name": name, "arguments": args, "type": "function"}}
}

func (b *oldBook) results(parts ...any) {
	if b.shape > shapeText {
		b.entry("TOOL_RESULTS", "tool", parts, nil)
		return
	}
	for _, p := range parts {
		b.entry("TOOL", "tool", []any{p}, nil)
	}
}

func resultPart(id, name, content string) any {
	return map[string]any{"kind": "tool_result", "tool_result": map[string]any{"tool_call_id": id, "name": name, "content": content, "is_error": false}}
}

// said adds a message and the whole turn that answered it. It stops where the
// old program ended, if this was its last turn.
func (b *oldBook) said(text string, end int) {
	b.turns++
	b.fresh = true
	b.at = b.at.Add(time.Minute)
	marker, more := markerOf(text), map[string]any{}
	if b.shape >= shapeStable {
		more["stable_turn_id"] = b.turn()
	}
	b.entry("USER_INPUT", "user", []any{textPart(text)}, more)
	if end == endAsked {
		return
	}
	round := 0
	for _, d := range parseScript(text) {
		mark := func(i int) (string, string) {
			return fmt.Sprintf("%s.%d.%d#1", marker, round, i), fmt.Sprintf("call_%s_%d_1_%d", marker, round, i)
		}
		answer := fmt.Sprintf("<%s.%d#1>", marker, round)
		if d.verb == "say" {
			if end == endCalled {
				return
			}
			b.speak(marker, round, answer)
			break
		}
		content, results := []any{textPart(answer + " running. ")}, []any{}
		for i := range max(1, d.n*btoi(d.verb == "many")) {
			m, id := mark(i)
			content = append(content, callPart(id, "shell", map[string]any{"command": "mark " + m + "; echo done-" + m}))
			results = append(results, resultPart(id, "shell", "done-"+m+"\n[exit 0]"))
		}
		b.entry("ASSISTANT", "assistant", content, nil)
		if end == endCalled {
			return
		}
		b.results(results...)
		round++
	}
	if b.shape >= shapeTurns && end == endDone {
		b.entry("TURN_COMPLETION", "", nil, map[string]any{"completion": map[string]any{"status": "completed", "completed_at": b.at, "duration_ms": 100}})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// speak adds the last answer of a turn.
func (b *oldBook) speak(marker string, round int, answer string) {
	id := fmt.Sprintf("call_%s_%d_1_0", marker, round)
	switch b.shape {
	case shapeText:
		b.entry("ASSISTANT", "assistant", []any{textPart(answer)}, nil)
		return
	case shapeSpeak:
		b.entry("ASSISTANT", "assistant", []any{callPart(id, "communicate", map[string]any{"message": answer, "end_turn": true})}, nil)
	default:
		b.entry("ASSISTANT", "assistant", []any{callPart(id, "communicate", map[string]any{"content": answer, "next": "send_and_end_turn"})}, nil)
	}
	if b.shape >= shapeTurns {
		b.entry("COMMUNICATE", "", nil, map[string]any{"communicate": map[string]any{"call_id": id, "end_turn": true, "message": answer}})
	}
	b.results(resultPart(id, "communicate", `{"accepted":true,"inbox":[]}`))
}

// foundChat puts a conversation of an older version on the disk.
func (r *Runner) foundChat(s Step) error {
	w := r.W
	cwd, began := w.path("home/work"), time.Date(2025, 11, 3, 8, s.Chat, 0, 0, time.UTC)
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		return err
	}
	b := &oldBook{shape: s.N, id: oldID(began, s.Chat), at: began}
	b.line(map[string]any{"kind": "header", "format_version": 2, "session_id": b.id, "created_at": began, "profile_id": "sim", "model": "sim-1", "working_dir": cwd, "system_prompt": "You are an agent."})
	texts := strings.Split(s.Text, " | ")
	for i, text := range texts {
		end := endDone
		if i == len(texts)-1 {
			end = int(s.For)
		}
		b.said(text, end)
		r.Sent = append(r.Sent, &Submission{Marker: markerOf(text), Chat: s.Chat, At: int64(i) - int64(len(texts)), Taken: true, text: text})
	}
	all := strings.Join(b.lines, "\n") + "\n"
	if s.For == endTorn {
		all = all[:len(all)-len(b.lines[len(b.lines)-1])/2]
	}
	dir := filepath.Join("home/.local/state/evener/projects", project.ID, "sessions")
	if err := os.MkdirAll(w.path(dir), 0o755); err != nil {
		return err
	}
	chat := &Chat{Slot: s.Chat, First: markerOf(s.Text), ID: b.id, File: w.path(filepath.Join(dir, b.id+".transcript.jsonl")), Cut: s.For == endCalled || s.For == endTorn && s.N > shapeText && s.N < shapeTurns}
	chat.past = true
	r.Chats[s.Chat] = chat
	meta := map[string]any{
		"id": b.id, "profile_id": "sim", "model": "sim-1", "config": map[string]any{"max_tool_rounds_per_input": -1},
		"env_info":   map[string]any{"working_dir": cwd, "platform": "linux", "os_version": "linux/amd64", "today": began.Format(time.DateOnly)},
		"created_at": began, "updated_at": b.at, "turn_count": b.turns, "original_prompt": texts[0],
	}
	if b.shape >= shapeStable {
		meta["name"], meta["name_source"] = "Old "+chat.First, "prompt"
	}
	j, _ := json.Marshal(meta)
	return cmp.Or(
		w.file(filepath.Join(dir, b.id+".meta.json"), string(j), 0o600),
		w.file(filepath.Join(dir, b.id+".transcript.jsonl"), all, 0o600),
	)
}

// oldID is the name of a session that began at some time.
func oldID(at time.Time, n int) string {
	var id uuid.UUID
	ms := at.UnixMilli()
	for i := range 6 {
		id[i] = byte(ms >> (8 * (5 - i)))
	}
	id[6], id[8], id[15] = 0x70, 0x80, byte(n)
	return identifier.EncodeUUID(id)
}

// past reports whether a message was dealt with before the run began.
func (r *Runner) past(marker string) bool {
	return slices.ContainsFunc(r.Sent, func(s *Submission) bool { return s.Marker == marker && s.At < 0 })
}
