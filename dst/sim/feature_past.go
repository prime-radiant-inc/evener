//go:build dst

package sim

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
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

// Before a message in the text of a found step: it had not run when the old
// program ended.
const (
	waits   = "+" // it is in the queue
	claimed = "~" // it was to be put into the running turn, which had just taken it
)

// What else the old program left, words of the mode of a found step.
const (
	leftFold  = "fold"  // the older half of the history was folded into a checkpoint
	leftJobs  = "jobs"  // a background job that was still running, and a helper of a kind that is retired
	leftSteer = "steer" // a reminder of the daemon that no turn had taken yet
	leftPin   = "pin"   // the person had pinned the conversation, when the index knew one machine only
	leftStar  = "star"  // and had made it a favourite
	leftShelf = "shelf" // and had archived it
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
			found := Step{Do: "found", Chat: s.Chat, N: r.n(shapes), For: int64(r.n(ends))}
			past := len(said)
			if found.N >= shapeStable && r.one(50) { // the older version kept a journal of the clients' messages
				for range r.pickInt(1, 1, 2, 4) {
					g.marker++
					said = append(said, fmt.Sprintf("%sm%d%s [say]", r.pick(waits, waits, claimed), g.marker, r.pick("", " [run 20]", " [many 3 10]")))
				}
			}
			var more []string
			for _, x := range []string{leftFold, leftJobs, leftSteer, leftPin, leftStar, leftShelf} {
				if r.one(30) && (x != leftFold || past > 1) {
					more = append(more, x)
				}
			}
			asks := found.N > shapeText && found.For == endDone && !strings.HasPrefix(said[len(said)-1], waits) && !strings.HasPrefix(said[len(said)-1], claimed) && r.one(40)
			if asks {
				said[len(said)-1] = fmt.Sprintf("%s [ask] [say]", markerOf(said[len(said)-1]))
			}
			found.Text, found.Mode = strings.Join(said, " | "), strings.Join(more, " ")
			at := g.at
			g.at = 0
			g.p.Steps = append(g.p.Steps, found)
			g.at = at
			g.add(Step{Do: "open", On: s.On, Chat: s.Chat})
			g.gap()
			if asks && r.one(70) {
				g.add(Step{Do: "answer", On: s.On, Chat: s.Chat, N: r.n(2)})
				g.gap()
			}
			s.Do, s.Host = "send", ""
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
		Check: (*Runner).checkPins,
		Do: map[string]func(r *Runner, c *Client, s Step){
			"found": func(r *Runner, _ *Client, _ Step) { r.step.did(true) }, // there since before the start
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

func (b *oldBook) turn() string {
	if b.shape < shapeTurns {
		return fmt.Sprintf("turn_%d", b.turns)
	}
	return fmt.Sprintf("turn_m%d", b.turns)
}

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
		if d.verb == "ask" { // the turn ends here, and the rest follows the answer
			_, id := mark(0)
			b.entry("ASSISTANT", "assistant", []any{callPart(id, "ask_user", map[string]any{"questions": []any{map[string]any{
				"header": "Q " + marker, "question": "which way for " + answer + "?",
				"options": []any{map[string]any{"label": "left", "description": "go left"}, map[string]any{"label": "right", "description": "go right"}},
			}}})}, nil)
			b.results(resultPart(id, "ask_user", "questions posted; answers arrive in the user's reply after your turn ends"))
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
	j := &oldJournal{session: b.id, queue: []any{}, journal: map[string]any{}, pending: map[string]any{}, slots: map[string]any{}}
	var texts []string
	for _, text := range strings.Split(s.Text, " | ") {
		if !strings.HasPrefix(text, waits) && !strings.HasPrefix(text, claimed) {
			texts = append(texts, text)
		}
		m, mode := strings.TrimLeft(text, waits+claimed), ""
		if strings.HasPrefix(text, claimed) {
			mode = "steer" // it goes before what waits in the queue
		}
		r.Sent = append(r.Sent, &Submission{Marker: markerOf(m), Chat: s.Chat, At: int64(len(r.Sent)) - 1000, Mode: mode, Taken: true, text: m})
	}
	for i, text := range texts {
		end := endDone
		if i == len(texts)-1 {
			end = int(s.For)
		}
		if i > 0 && i == len(texts)/2 && slices.Contains(strings.Fields(s.Mode), leftFold) {
			b.fold(texts[:i])
		}
		b.said(text, end)
	}
	for _, text := range strings.Split(s.Text, " | ")[len(texts):] {
		j.wait(text[1:], text[:1] == claimed, b.turns)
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
	if err := r.leftOver(s, b, j, dir); err != nil {
		return err
	}
	line, _ := json.Marshal(meta)
	return cmp.Or(
		w.file(filepath.Join(dir, b.id+".meta.json"), string(line), 0o600),
		w.file(filepath.Join(dir, b.id+".transcript.jsonl"), all, 0o600),
	)
}

// fold adds a checkpoint in the form that knew no order between what the
// person and the agent had said.
func (b *oldBook) fold(texts []string) {
	users, _ := json.Marshal(texts)
	said := fmt.Sprintf("<user_messages>%s</user_messages>\n<agent_responses>[]</agent_responses>", users)
	if b.shape == shapeText {
		said = "Original task: " + texts[0]
	}
	b.entry("CHECKPOINT", "user", []any{textPart("[CONTEXT CHECKPOINT]\n" + said + "\n[END CHECKPOINT]")}, nil)
}

// oldJournal is the journal of the clients' messages in its first form: it does
// not say who sent a message, nor how often the conversation has changed.
type oldJournal struct {
	session string
	n       int
	queue   []any
	steers  []string
	journal map[string]any
	pending map[string]any
	slots   map[string]any
}

// wait adds a message that has not run.
func (j *oldJournal) wait(text string, steer bool, turns int) {
	j.n++
	id, turn := fmt.Sprintf("old-%s-%d", markerOf(text), j.n), fmt.Sprintf("turn_m%d", turns+j.n)
	input := []any{map[string]any{"type": "text", "text": text}}
	payload, _ := json.Marshal(map[string]any{"clientMutationId": id, "input": input, "ref": "local:" + j.session})
	hash := sha256.Sum256(payload)
	record := map[string]any{"client_mutation_id": id, "method": "turn/queue", "payload": json.RawMessage(payload), "payload_hash": hex.EncodeToString(hash[:]),
		"stable_turn_id": turn, "operation_state": "applied", "execution_state": "accepted", "projection_state": "pending", "attempt_generation": 1}
	if steer {
		record["method"], record["execution_state"] = "turn/steer", "claimed"
		j.pending[id] = map[string]any{"client_mutation_id": id, "method": "turn/steer", "input": input, "execution_state": "claimed", "turn_id": turn, "projection_state": "pending"}
		j.steers = append(j.steers, id)
	} else {
		entry := fmt.Sprintf("queue_%d", j.n)
		record["stable_queue_entry_ids"] = []string{entry}
		j.queue = append(j.queue, map[string]any{"id": entry, "client_mutation_id": id, "input": input})
		j.slots[id] = map[string]any{"turn_id": "", "slots": 1}
	}
	j.journal[id] = record
}

// leftOver writes what an old program left beside the conversation.
func (r *Runner) leftOver(s Step, b *oldBook, j *oldJournal, dir string) error {
	w, project := r.W, filepath.Dir(dir)
	put := func(path string, values ...any) error {
		var lines strings.Builder
		for _, v := range values {
			x, _ := json.Marshal(v)
			lines.Write(append(x, '\n'))
		}
		path = filepath.Join(project, path)
		if err := os.MkdirAll(w.path(filepath.Dir(path)), 0o755); err != nil {
			return err
		}
		return w.file(path, lines.String(), 0o600)
	}
	if j.n > 0 {
		store := map[string]any{"version": 1, "session_id": b.id, "accepted_turns": b.turns, "journal": j.journal, "input_queue": j.queue, "queue_revision": j.n,
			"next_turn_sequence": b.turns + j.n, "next_queue_entry_sequence": j.n, "budget_reservations": j.slots, "pending_executions": j.pending}
		if j.steers != nil {
			store["steering_order"] = j.steers
		}
		if err := put("mutations/"+b.id+".json", store); err != nil {
			return err
		}
	}
	for _, x := range strings.Fields(s.Mode) {
		var err error
		switch x {
		case leftJobs:
			job := func(seq int, kind string, more map[string]any) map[string]any {
				e := map[string]any{"kind": kind, "seq": seq, "ts": b.at, "job_id": fmt.Sprintf("job_%s_%d", b.id, seq)}
				maps.Copy(e, more)
				return e
			}
			err = put("sessions/"+b.id+"/jobs.jsonl",
				job(1, "job_started", map[string]any{"type": "delegate", "task": "look around", "owner_session_id": b.id, "started_at": b.at}),
				job(2, "job_started", map[string]any{"type": "shell", "command": "sleep 900", "background": true, "owner_session_id": b.id, "visible_to_session_id": b.id, "started_at": b.at}))
		case leftSteer:
			err = put("queues/"+b.id+".json", map[string]any{"steering": []any{map[string]any{"text": "<system-reminder>\nThe task list is empty.\n</system-reminder>"}}})
		case leftPin:
			err = r.old("INSERT OR IGNORE INTO pin_section VALUES ('"+oldPin+"', 'Mine', 'mine', 1, 1)", "INSERT INTO session_pin VALUES ('"+b.id+"', '"+oldPin+"', 1)")
		case leftStar:
			err = r.old("INSERT INTO favorite VALUES ('session', '" + b.id + "', 1, 1)")
		case leftShelf:
			err = r.old("INSERT INTO archive VALUES ('session', '" + b.id + "', 1, 1)")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

const oldPin = "s1" // the section that the old version pinned to

func (r *Runner) index() (*sql.DB, error) {
	return sql.Open("sqlite", r.W.path("home/.local/state/evener/index.db"))
}

// old writes into tables that have no column for the machine of a conversation.
func (r *Runner) old(rows ...string) error {
	db, err := r.index()
	if err != nil {
		return err
	}
	defer db.Close()
	for _, x := range append([]string{
		"CREATE TABLE IF NOT EXISTS archive (kind TEXT NOT NULL, id TEXT NOT NULL, archived INTEGER NOT NULL, decided_at INTEGER NOT NULL, PRIMARY KEY (kind, id))",
		"CREATE TABLE IF NOT EXISTS favorite (kind TEXT NOT NULL, id TEXT NOT NULL, favorited INTEGER NOT NULL, decided_at INTEGER NOT NULL, PRIMARY KEY (kind, id))",
		"CREATE TABLE IF NOT EXISTS pin_section (id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, name_key TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)",
		"CREATE TABLE IF NOT EXISTS session_pin (session_id TEXT NOT NULL PRIMARY KEY, section_id TEXT NOT NULL REFERENCES pin_section(id) ON DELETE CASCADE, assigned_at INTEGER NOT NULL)",
	}, rows...) {
		if _, err := db.Exec(x); err != nil {
			return fmt.Errorf("write the old index: %w", err)
		}
	}
	return nil
}

// checkPins looks for what the person had decided under the old version. No
// step takes it back, though an archived conversation may return by itself.
func (r *Runner) checkPins(*Evidence) {
	db, err := r.index()
	if err != nil {
		r.W.fault("harness", err.Error())
		return
	}
	defer db.Close()
	for _, s := range r.Plan.Steps {
		if s.Do != "found" {
			continue
		}
		if r.Chats[s.Chat].Gone == "deleted" { // and what was noted with it
			continue
		}
		first := r.Chats[s.Chat].ID
		for _, c := range r.chats() { // the decision keeps the name from before the conversation was cleared
			if c.Of == s.Chat && c.past {
				first = c.ID
				break
			}
		}
		for _, x := range [][3]string{
			{leftPin, "SELECT section_id FROM session_pin WHERE source = '' AND session_id = ?", oldPin},
			{leftStar, "SELECT favorited FROM favorite WHERE source = '' AND kind = 'session' AND id = ?", "1"},
			{leftShelf, "SELECT 'kept' FROM archive WHERE source = '' AND kind = 'session' AND id = ?", "kept"},
		} {
			if !slices.Contains(strings.Fields(s.Mode), x[0]) {
				continue
			}
			// Somebody may have decided otherwise since. Then what holds is checked with their decisions.
			if what := map[string]string{leftPin: "section", leftStar: "favorite", leftShelf: "archived"}[x[0]]; r.W.decided(what, first) != nil || r.W.decided(what, r.Chats[s.Chat].ID) != nil {
				continue
			}
			var now string
			if err := db.QueryRow(x[1], first).Scan(&now); err != nil || now != x[2] {
				r.W.fault("lost", fmt.Sprintf("an older version noted %q for chat %d, and that is gone: %q %v", x[0], s.Chat, now, err))
			}
		}
	}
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
