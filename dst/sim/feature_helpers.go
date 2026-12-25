//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	delegateID = regexp.MustCompile(`\\?"delegate_id\\?":\s*\\?"(dlg_[0-9A-Za-z]+)`)
	childID    = regexp.MustCompile(`\\?"child_session_id\\?":\s*\\?"([0-9A-Za-z]+)`)
	jobID      = regexp.MustCompile(`log job:(job_[0-9A-Za-z_]+)`)
	noteMark   = regexp.MustCompile(`N-[md][0-9]+\.[0-9]+\.[0-9]+#[0-9]+`)
	linkMark   = regexp.MustCompile(`L-[md][0-9]+\.[0-9]+\.[0-9]+#[0-9]+`)
	watchMark  = regexp.MustCompile(`W-[md][0-9]+\.[0-9]+\.[0-9]+#[0-9]+`)
)

// share is how long the i-th of several pieces of work takes, in ms. Each ends
// before the one ahead of it, or, with every third time, all end together.
func share(ms, i int) int {
	if ms%3 == 0 {
		return ms + i*(ms%7)
	}
	return ms / (i + 1)
}

// Background work: what jobs, helpers and timers report must reach the
// conversation that started them once.
var _ = Register(&Feature{
	Name:         "background",
	ScriptWeight: 60,
	Script: func(g *generator) string {
		switch g.r.n(5) {
		case 0:
			return fmt.Sprintf("load job_watch] [timer %d", g.r.in(60, 90))
		case 1:
			g.helpers += 3
			return fmt.Sprintf("helpers %d %d", g.helpers-2, g.r.in(20, 4000))
		case 2:
			return fmt.Sprintf("jobs %d %d", g.r.in(2, 4), g.r.in(50, 5000))
		case 3:
			return fmt.Sprintf("load notes_agent_set] [note %d", g.r.n(1000))
		}
		return fmt.Sprintf("link %d", g.r.n(1000))
	},
	Model: map[string]func(t *Round, d directive){
		"load": func(t *Round, d directive) {
			t.Tool("tool_search", map[string]any{"intent": "Loading a tool", "names": []any{d.word}})
		},
		"timer": func(t *Round, d directive) {
			t.Tool("job_watch", map[string]any{"operation": "create", "after_seconds": max(d.n, 60), "note": "W-" + t.ID(0)})
		},
		"helpers": func(t *Round, d directive) {
			for i := range 3 {
				t.Tool("delegate", map[string]any{"intent": "Helping", "prompt": fmt.Sprintf("d%d [run %d][say]", 1000+d.n+i, max(d.m, 20)/(i+1)), "name": fmt.Sprintf("helper-%d", d.n+i)})
			}
		},
		"jobs": func(t *Round, d directive) {
			for i := range max(d.n, 1) {
				t.Tool("shell", map[string]any{"mode": "background", "command": fmt.Sprintf("mark %s; sleep %.3f; echo done-%s", t.ID(i), float64(share(d.m, i))/1000, t.ID(i))})
			}
		},
		"note": func(t *Round, d directive) {
			t.Tool("notes_agent_set", map[string]any{"content": "N-" + t.ID(0)})
		},
		"link": func(t *Round, d directive) {
			t.Tool("urls_add", map[string]any{"intent": "Linking", "url": "https://example.com/" + fmt.Sprint(d.n), "label": "L-" + t.ID(0)})
		},
	},
	Check: func(r *Runner, e *Evidence) {
		for _, c := range r.chats() {
			rec := e.Records[c.Slot]
			if rec == nil || c.Daemon == nil {
				continue
			}
			note, saved := "", stateOf(c)
			for _, x := range rec.Entries {
				for _, call := range x.Calls {
					if !call.Result && call.Name == "notes_agent_set" {
						note = noteMark.FindString(x.Raw)
					}
				}
			}
			if c.From != nil && note != "" && strings.Contains(contentOf(c.From.File), note) {
				continue // a copy takes over the conversation, not the note beside it
			}
			if done := rec.results("notes_agent_set"); note != "" && done && !strings.Contains(saved, note) {
				r.W.fault("lost", fmt.Sprintf("the note %s of chat %d was reported as recorded, but is not saved", note, c.Slot))
			}
		}
	},
})

func contentOf(file string) string {
	b, _ := os.ReadFile(file)
	return string(b)
}

// stateOf is what is saved about a conversation besides its record.
func stateOf(c *Chat) string {
	var b strings.Builder
	files, _ := filepath.Glob(strings.TrimSuffix(c.File, ".transcript.jsonl") + "*")
	more, _ := filepath.Glob(strings.TrimSuffix(c.File, ".transcript.jsonl") + "/*")
	for _, f := range append(files, more...) {
		if f == c.File || strings.HasSuffix(f, ".api.jsonl") {
			continue
		}
		if text, err := os.ReadFile(f); err == nil {
			b.Write(text)
		}
	}
	return b.String()
}

// results reports whether the last call of a tool has a result.
func (rec *Record) results(tool string) bool {
	id, done := "", false
	for _, x := range rec.Entries {
		for _, c := range x.Calls {
			if !c.Result && c.Name == tool {
				id, done = c.ID, false
			} else if c.Result && c.ID == id {
				done = !strings.Contains(c.Text, "rror")
			}
		}
	}
	return done
}

// plain undoes the ways in which a quoted answer is written.
var plain = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", "&lt;", "<", "&gt;", ">")

// sawEnd reports whether the model asked for the state of a job and read there
// that it had ended. That takes the place of the notice.
func sawEnd(text, job string) bool {
	return regexp.MustCompile(`job_id\\*":\\*"` + regexp.QuoteMeta(job) + `\\*"[^{}]*ended_at\\*":`).MatchString(text)
}

// checkDeliveries checks that every report of a job, a helper or a timer that
// a living session was promised arrived in it, once.
func (r *Runner) checkDeliveries(records map[int]*Record) {
	for _, c := range r.chats() {
		rec := records[c.Slot]
		if rec == nil || c.Daemon == nil {
			continue
		}
		count := map[string]int{}
		var told strings.Builder
		for _, x := range rec.Entries {
			if x.Attention != "" {
				count[x.Attention]++
			}
			if x.Kind == "STEERING" || x.Kind == "USER_INPUT" || x.Kind == "SYSTEM" {
				told.WriteString(x.Text)
			}
			for _, call := range x.Calls {
				if call.Result {
					told.WriteString(call.Text) // the model may have asked by itself
				}
			}
		}
		for id, n := range count {
			if n > 1 {
				r.W.fault("repeated", fmt.Sprintf("notice %s was delivered %d times to chat %d", id, n, c.Slot))
			}
		}
		if c.Daemon.Exited || rec.asking() || c.Gone == "cleared" {
			continue // delivered when the session is resumed, or has its answer
		}
		text := plain.Replace(told.String())
		for _, x := range rec.Entries {
			if x.Old { // the source of a copy is told how that ended
				continue
			}
			for _, call := range x.Calls {
				if !call.Result {
					continue
				}
				if m := jobID.FindStringSubmatch(call.Text); m != nil && !strings.Contains(text, `<job-notification job_id="`+m[1]) && !sawEnd(text, m[1]) && !c.copied(m[1]) {
					r.W.fault("lost", fmt.Sprintf("chat %d never heard that background job %s ended", c.Slot, m[1]))
				}
				d, child := delegateID.FindStringSubmatch(call.Text), childID.FindStringSubmatch(call.Text)
				if d == nil || child == nil || r.isLost(child[1]) || c.From != nil && parentOf(c, child[1]) != c.ID {
					continue
				}
				said := r.lastWords(c, child[1])
				if said != "" && !strings.Contains(text, said) && !brokeOff(text, d[1]) {
					r.W.fault("lost", fmt.Sprintf("chat %d never heard the answer %s of helper %s", c.Slot, said, d[1]))
				}
			}
		}
	}
}

// parentOf is the session that asked for a helper. A copy of a conversation
// shows the helpers of its original, whose reports go to the original alone.
func parentOf(c *Chat, helper string) string {
	var meta struct {
		Parent string `json:"parent_session_id"`
	}
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(c.File), helper+".meta.json"))
	_ = json.Unmarshal(b, &meta)
	return meta.Parent
}

// copied reports whether a job belongs to the conversation that this one is a
// copy of, or to one further back. Only its owner is told of its end.
func (c *Chat) copied(job string) bool {
	for from := c.From; from != nil; from = from.From {
		if from.ID != "" && strings.Contains(job, from.ID) {
			return true
		}
	}
	return false
}

// brokeOff reports whether a conversation was told that a helper's work ended
// without a report. What it had said is then to be read in its own record.
func brokeOff(text, id string) bool {
	for _, notice := range report.FindAllString(text, -1) {
		if strings.Contains(notice, `delegate_id="`+id+`"`) && strings.Contains(notice, `"kind":"terminal_error"`) {
			return true
		}
	}
	return false
}

// lastWords is the mark of the last answer that a session gave to its caller.
func (r *Runner) lastWords(parent *Chat, session string) string {
	rec, err := ReadRecord(filepath.Join(filepath.Dir(parent.File), session+".transcript.jsonl"))
	if err != nil {
		return ""
	}
	for _, x := range slices.Backward(rec.Entries) {
		if x.Kind == "COMMUNICATE" {
			return answerMark.FindString(plain.Replace(x.Raw))
		}
	}
	return ""
}
