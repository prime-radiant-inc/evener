//go:build dst

package sim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// work is a background command as the session that started it has saved it.
type work struct {
	owner      string
	mark       string // of its command
	began      time.Time
	ended      int
	background bool
	pending    bool // the owner is to be told that it ended
	told       bool
}

var commandMark = regexp.MustCompile(`^mark ([^;]+);`)

// helper is a delegate as the first session of its tree has saved it.
type helper struct {
	broken   bool // its last run failed or was stopped
	id, name string
	parent   string // the helper that started it, or none
	session  string
	open     bool // at work
	inline   bool // the caller waits for the answer in the same call
	stopped  bool
	reports  []string        // the ends of its work that its caller is to hear of, by the name of the notice
	received map[string]bool // reports the caller has confirmed
	notices  map[string]bool // what it is still to be told
	unlike   []string        // ends of its work of which two accounts were saved that differ
}

func jsonLines[T any](file string, f func(x T)) {
	data, _ := os.ReadFile(file)
	for line := range bytes.Lines(data) {
		var x T
		if json.Unmarshal(line, &x) == nil {
			f(x)
		}
	}
}

type jobEvent struct {
	Kind       string    `json:"kind"`
	ID         string    `json:"job_id"`
	Owner      string    `json:"owner_session_id"`
	At         time.Time `json:"started_at"`
	Command    string    `json:"command"`
	Background bool      `json:"background"`
}

func readJobs(file string) map[string]*work {
	jobs := map[string]*work{}
	jsonLines(file, func(e jobEvent) {
		if e.ID == "" {
			return
		}
		w := jobs[e.ID]
		if w == nil {
			w = &work{}
			jobs[e.ID] = w
		}
		switch e.Kind {
		case "job_started":
			w.owner, w.began, w.background = e.Owner, e.At, e.Background
			if m := commandMark.FindStringSubmatch(e.Command); m != nil {
				w.mark = m[1]
			}
		case "job_finished":
			w.ended++
		case "job_notification_pending":
			w.pending = true
		case "job_notification_delivered", "job_notification_consumed":
			w.told = true
		}
	})
	return jobs
}

type helperEvents struct {
	Events []struct {
		Kind    string `json:"kind"`
		ID      string `json:"delegate_id"`
		Created struct {
			Descriptor struct {
				Name    string `json:"name"`
				Parent  string `json:"parent_delegate_id"`
				Session string `json:"child_session_id"`
			} `json:"descriptor"`
		} `json:"created"`
		Started struct {
			Inline bool `json:"inline_only"`
		} `json:"run_started"`
		Finished struct {
			Delivery string `json:"delivery_id"`
			Outcome  struct {
				Status string `json:"status"`
			} `json:"outcome"`
			Packet struct {
				Metadata struct {
					Outcome string `json:"outcome"`
				} `json:"metadata"`
			} `json:"packet"`
		} `json:"run_finished"`
		Received struct {
			Delivery string `json:"delivery_id"`
		} `json:"delivery_acknowledged"`
		Queued struct {
			ID string `json:"attention_id"`
		} `json:"attention_queued"`
		Resolved struct {
			ID string `json:"attention_id"`
		} `json:"attention_resolved"`
		Held struct {
			ID string `json:"attention_id"`
		} `json:"attention_held"`
	} `json:"events"`
}

func readHelpers(file string) map[string]*helper {
	all := map[string]*helper{}
	jsonLines(file, func(batch helperEvents) {
		for _, e := range batch.Events {
			h := all[e.ID]
			if h == nil {
				h = &helper{id: e.ID, received: map[string]bool{}, notices: map[string]bool{}}
				all[e.ID] = h
			}
			switch e.Kind {
			case "delegate_created":
				d := e.Created.Descriptor
				h.name, h.parent, h.session = d.Name, d.Parent, d.Session
			case "delegate_run_started":
				h.open, h.inline, h.broken = true, e.Started.Inline, false
			case "delegate_run_finished":
				h.open, h.broken = false, e.Finished.Outcome.Status != "completed"
				if as, told := e.Finished.Outcome.Status, e.Finished.Packet.Metadata.Outcome; told != "" && (as == "completed") != (told == "completed") {
					h.unlike = append(h.unlike, fmt.Sprintf("it is %s, but its caller is told it is %s", as, told))
				}
				if id := e.Finished.Delivery; id != "" && !h.inline {
					h.reports = append(h.reports, "delegate:"+id)
				}
			case "delegate_delivery_acknowledged":
				h.received["delegate:"+e.Received.Delivery] = true
			case "delegate_attention_queued":
				h.notices[e.Queued.ID] = true
			case "delegate_attention_resolved":
				delete(h.notices, e.Resolved.ID)
			case "delegate_attention_held":
				delete(h.notices, e.Held.ID)
			case "delegate_subtree_stop_requested":
				h.stopped = true
			}
		}
	})
	return all
}

// checkWork looks at everything that was started in the background, by
// conversations and by helpers of any depth. In a conversation that is alive
// it has ended, and the one that started it was told so, once. What belongs to
// a helper with a damaged file has to come to an end only at last.
func (r *Runner) checkWork(last bool) {
	for _, c := range r.chats() {
		if c.File == "" {
			continue
		}
		root, err := ReadRecord(c.File)
		if err != nil {
			continue // reported with the records
		}
		dir := strings.TrimSuffix(c.File, ".transcript.jsonl")
		alive := c.Daemon != nil && !c.Daemon.Exited && !r.stopPressed(c) && !root.asking()
		helpers := readHelpers(filepath.Join(dir, "delegates.jsonl"))
		above := func(id string, is func(h *helper) bool) bool { // it, or somebody above it
			for h := helpers[id]; h != nil; h = helpers[h.parent] {
				if is(h) {
					return true
				}
			}
			return false
		}
		stopped := func(h *helper) bool { return h.stopped }
		damaged := func(h *helper) bool { return r.isLost(h.session) }
		sessions := map[string]*Record{c.ID: root}
		names := map[string]string{c.ID: fmt.Sprintf("chat %d", c.Slot)}
		calm := map[string]bool{c.ID: alive}
		for _, id := range slices.Sorted(maps.Keys(helpers)) {
			h := helpers[id]
			rec, err := ReadRecord(filepath.Join(filepath.Dir(c.File), h.session+".transcript.jsonl"))
			if err != nil && !os.IsNotExist(err) && !damaged(h) {
				r.W.fault("rewritten", fmt.Sprintf("helper %s of chat %d: %v", h.name, c.Slot, err))
			}
			sessions[h.session], names[h.session] = rec, fmt.Sprintf("helper %s of chat %d", h.name, c.Slot)
			calm[h.session] = alive && !above(id, stopped) && !above(id, damaged)
		}
		for _, id := range slices.Sorted(maps.Keys(helpers)) {
			h := helpers[id]
			boss := c.ID
			if p := helpers[h.parent]; p != nil {
				boss = p.session
			}
			heard := sessions[boss].notices()
			for _, x := range h.unlike {
				r.W.fault("disagree", fmt.Sprintf("work of %s ended: %s", names[h.session], x))
			}
			for _, d := range sessions[boss].refused("delegate_send", h.id) {
				if slices.ContainsFunc(sessions[h.session].entries(), func(x Entry) bool { return slices.Contains(markersIn(x.Text), d) }) {
					r.W.fault("disagree", fmt.Sprintf("message %s to %s was refused, but it is saved there", d, names[h.session]))
				}
			}
			for _, x := range h.reports {
				switch n := heard[x]; {
				case n > 1:
					r.W.fault("repeated", fmt.Sprintf("report %s of %s was delivered %d times", x, names[h.session], n))
				case !calm[h.session] || !calm[boss]:
				case !h.received[x] && helpers[h.parent] != nil && helpers[h.parent].broken:
					r.W.known("helper that ended badly", fmt.Sprintf("report %s of %s waits until somebody writes to its caller", x, names[h.session]))
				case !h.received[x]:
					r.W.fault("stuck", fmt.Sprintf("report %s of %s waits to be delivered for ever", x, names[h.session]))
				case n == 0:
					r.W.fault("lost", fmt.Sprintf("report %s of %s counts as delivered, but %s never got it", x, names[h.session], names[boss]))
				}
			}
			if !calm[h.session] && !(last && alive && !above(id, stopped)) {
				continue
			}
			if h.open {
				r.W.fault("stuck", fmt.Sprintf("%s is at work for ever", names[h.session]))
			}
			for _, x := range slices.Sorted(maps.Keys(h.notices)) {
				if h.broken { // its caller knows, and it goes on only when that one writes to it
					r.W.known("helper that ended badly", fmt.Sprintf("%s has yet to be told %s", names[h.session], x))
					continue
				}
				r.W.fault("stuck", fmt.Sprintf("%s has yet to be told %s", names[h.session], x))
			}
		}
		for _, session := range slices.Sorted(maps.Keys(sessions)) {
			jobs := readJobs(filepath.Join(filepath.Dir(c.File), session, "jobs.jsonl"))
			for _, id := range slices.Sorted(maps.Keys(jobs)) {
				w := jobs[id]
				if w.owner != session {
					continue // a copy, for the one above
				}
				if w.ended > 1 {
					r.W.fault("repeated", fmt.Sprintf("%s of %s ended %d times", id, names[session], w.ended))
				}
				if !calm[session] {
					continue
				}
				if w.ended == 0 && session != c.ID && w.began.UnixNano() < c.Daemon.Start {
					// A helper is not looked after until somebody needs it again.
					r.W.known("helper's lost command", fmt.Sprintf("%s of %s runs for ever", id, names[session]))
				} else if w.ended == 0 {
					r.W.fault("stuck", fmt.Sprintf("%s of %s runs for ever", id, names[session]))
				} else if w.pending && !w.told && session != c.ID && w.began.UnixNano() < c.Daemon.Start {
					r.W.known("helper's lost command", fmt.Sprintf("%s sleeps and has yet to be told that %s ended", names[session], id))
				} else if w.pending && !w.told && c.Gone != "cleared" {
					r.W.fault("stuck", fmt.Sprintf("%s was never told that %s ended", names[session], id))
				}
			}
		}
	}
}

// asking reports whether the conversation waits for an answer of the person,
// which comes as a message. Nothing else is told to the model until then.
func (rec *Record) asking() bool {
	open := false
	for _, x := range rec.Entries {
		open = (open || slices.ContainsFunc(x.Calls, func(c SavedCall) bool { return c.Name == "ask_user" && !c.Result })) && x.Kind != "USER_INPUT"
	}
	return open
}

// entries are the entries of a record, if there is one.
func (rec *Record) entries() []Entry {
	if rec == nil {
		return nil
	}
	return rec.Entries
}

// refused lists the messages in calls of a tool that failed. A call that a
// crash cut off did not fail: its result says that nobody knows.
func (rec *Record) refused(tool, to string) []string {
	var out []string
	sent := map[string][]string{}
	for _, x := range rec.entries() {
		for _, c := range x.Calls {
			switch {
			case !c.Result && c.Name == tool && c.To == to:
				sent[c.ID] = markersIn(c.Says)
			case c.Result && c.Failed && !strings.Contains(c.Text, "interrupted before recording output"):
				out = append(out, sent[c.ID]...)
			}
		}
	}
	return out
}

// notices counts the notices in a record by their identity.
func (rec *Record) notices() map[string]int {
	out := map[string]int{}
	if rec != nil {
		for _, x := range rec.Entries {
			if x.Attention != "" && x.Kind != "ATTENTION_RESOLUTION" {
				out[x.Attention]++
			}
		}
	}
	return out
}

// stopPressed reports whether somebody pressed Stop in a conversation.
func (r *Runner) stopPressed(c *Chat) bool {
	return slices.ContainsFunc(r.Ends, func(e End) bool { return e.Session == c.ID && e.Why == "stopped" })
}
