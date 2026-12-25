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
	"syscall"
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
	id, name string
	parent   string // the helper that started it, or none
	session  string
	account  string    // with the model provider
	open     bool      // at work
	gaveUp   time.Time // when its last work ended with an error of its own
	inline   bool      // the caller waits for the answer in the same call
	stopped  bool
	stopping bool            // somebody has it stopped, and that is not finished
	busy     [][2]time.Time  // when it was at work; the last may have no end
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
				Account string `json:"resolved_profile_id"`
			} `json:"descriptor"`
		} `json:"created"`
		Started struct {
			Inline bool      `json:"inline_only"`
			At     time.Time `json:"started_at"`
		} `json:"run_started"`
		Finished struct {
			Delivery string `json:"delivery_id"`
			Outcome  struct {
				Status string    `json:"status"`
				Reason string    `json:"reason"`
				At     time.Time `json:"ended_at"`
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
				h.name, h.parent, h.session, h.account = d.Name, d.Parent, d.Session, d.Account
			case "delegate_run_started":
				h.open, h.inline, h.gaveUp = true, e.Started.Inline, time.Time{}
				h.busy = append(h.busy, [2]time.Time{e.Started.At})
			case "delegate_run_finished":
				h.open = false
				if e.Finished.Outcome.Reason == "run_error" {
					h.gaveUp = e.Finished.Outcome.At
				}
				if n := len(h.busy); n > 0 {
					h.busy[n-1][1] = e.Finished.Outcome.At
				}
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
				h.stopped, h.stopping = true, true
			case "delegate_subtree_stop_completed":
				h.stopping = false
			}
		}
	})
	return all
}

// hurt reports whether a helper has lost something that it cannot work without.
func (r *Runner) hurt(h *helper) bool {
	return r.isLost(h.session) || r.unaccounted(h)
}

// unaccounted reports whether a helper works with an account that the owner has
// removed since. Nothing can bring it back, so what it is owed goes to the
// conversation at once.
func (r *Runner) unaccounted(h *helper) bool {
	return r.without != "" && h.account == r.without && !r.isLost(h.session)
}

// unreadable reports whether a file that a helper cannot work without is there
// but damaged. Evener keeps such a helper, and what it is to be told, for the
// day when somebody repairs the file.
func (r *Runner) unreadable(h *helper) bool {
	return slices.ContainsFunc(r.spoils, func(s spoiled) bool {
		return losable[s.kind] && s.left != nil && strings.Contains(s.path, h.session)
	})
}

// stranded counts the hurt helpers whose work is still to be given up.
func (r *Runner) stranded() int {
	n := 0
	for _, c := range r.chats() {
		if c.File == "" {
			continue
		}
		for _, h := range readHelpers(filepath.Join(strings.TrimSuffix(c.File, ".transcript.jsonl"), "delegates.jsonl")) {
			n += btoi(len(h.notices) > 0 && r.hurt(h) && !r.unreadable(h))
		}
	}
	return n
}

// checkWork looks at everything that was started in the background, by
// conversations and by helpers of any depth. In a conversation that is alive
// it has ended, and the one that started it was told so, once. What belongs to
// a helper with a damaged file has to come to an end only at last; before that
// checkWork returns whether some of it has not.
func (r *Runner) checkWork(last bool) (open bool) {
	for _, c := range r.chats() {
		if c.File == "" {
			continue
		}
		root, err := ReadRecord(c.File)
		if err != nil {
			continue // reported with the records
		}
		dir := strings.TrimSuffix(c.File, ".transcript.jsonl")
		alive := c.Daemon != nil && !c.Daemon.Exited && !r.stopPressed(c) && !root.asking() && c.Gone != "cleared"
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
		sessions := map[string]*Record{c.ID: root}
		names := map[string]string{c.ID: fmt.Sprintf("chat %d", c.Slot)}
		calm := map[string]bool{c.ID: alive}
		for _, id := range slices.Sorted(maps.Keys(helpers)) {
			h := helpers[id]
			rec, err := ReadRecord(filepath.Join(filepath.Dir(c.File), h.session+".transcript.jsonl"))
			if err != nil && !os.IsNotExist(err) && !r.hurt(h) {
				r.W.fault("rewritten", fmt.Sprintf("helper %s of chat %d: %v", h.name, c.Slot, err))
			}
			sessions[h.session], names[h.session] = rec, fmt.Sprintf("helper %s of chat %d", h.name, c.Slot)
			if last {
				r.checkNumbers(rec, names[h.session])
			}
			calm[h.session] = alive && !above(id, stopped) && !above(id, r.hurt)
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
			there := func(m string) bool {
				return slices.ContainsFunc(sessions[h.session].entries(), func(x Entry) bool { return slices.Contains(markersIn(x.Text), m) })
			}
			for _, d := range sessions[boss].sent(h.id, func(c SavedCall) bool {
				return c.Failed && !strings.Contains(c.Text, "interrupted before recording output") // then nobody knows
			}) {
				if there(d) {
					r.W.fault("disagree", fmt.Sprintf("message %s to %s was refused, but it is saved there", d, names[h.session]))
				}
			}
			for _, d := range sessions[boss].sent(h.id, func(c SavedCall) bool { return !c.Failed && handedOver.MatchString(c.Text) }) {
				if !there(d) && !r.hurt(h) {
					r.W.fault("lost", fmt.Sprintf("message %s was handed to %s at its work, but it is not saved there", d, names[h.session]))
				}
			}
			for _, x := range h.reports {
				switch n := heard[x]; {
				case n > 1:
					r.W.fault("repeated", fmt.Sprintf("report %s of %s was delivered %d times", x, names[h.session], n))
				case !calm[h.session] || !calm[boss]:
				case !h.received[x] && helpers[h.parent] != nil && helpers[h.parent].gaveUp.UnixNano() >= c.Daemon.Start: // it rests until somebody asks it again
				case !h.received[x]:
					r.W.fault("stuck", fmt.Sprintf("report %s of %s waits to be delivered for ever", x, names[h.session]))
				case n == 0:
					r.W.fault("lost", fmt.Sprintf("report %s of %s counts as delivered, but %s never got it", x, names[h.session], names[boss]))
				}
			}
			if h.stopping && alive && last {
				r.W.fault("stuck", fmt.Sprintf("the stop of %s is never finished", names[h.session]))
			}
			if alive && !above(id, stopped) && r.unaccounted(h) && h.gaveUp.UnixNano() < c.Daemon.Start {
				for _, x := range slices.Sorted(maps.Keys(h.notices)) {
					r.W.fault("stuck", fmt.Sprintf("nobody was told %s, which %s was owed when its account was removed", x, names[h.session]))
				}
				continue
			}
			if !calm[h.session] && !(last && alive && !above(id, stopped)) {
				open = open || (h.open || len(h.notices) > 0) && alive && !above(id, stopped)
				continue
			}
			if h.open {
				r.W.fault("stuck", fmt.Sprintf("%s is at work for ever", names[h.session]))
			}
			if h.gaveUp.UnixNano() >= c.Daemon.Start {
				continue // this daemon lets it rest until somebody asks it again
			}
			if above(id, r.unreadable) {
				continue
			}
			for _, x := range slices.Sorted(maps.Keys(h.notices)) {
				r.W.fault("stuck", fmt.Sprintf("%s has yet to be told %s", names[h.session], x))
			}
		}
		r.checkWatches(c, sessions, names, calm)
		for _, session := range slices.Sorted(maps.Keys(sessions)) {
			if last {
				r.checkCured(sessions[session], names[session])
			}
			heard := sessions[session].notices()
			for _, x := range slices.Sorted(maps.Keys(heard)) {
				if n := heard[x]; n > 1 && session != c.ID && !strings.HasPrefix(x, "delegate:") {
					r.W.fault("repeated", fmt.Sprintf("notice %s was delivered %d times to %s", x, n, names[session]))
				}
			}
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
				if session != c.ID && w.began.UnixNano() < c.Daemon.Start && (w.ended == 0 || w.pending && !w.told) {
					// A helper is not looked after until somebody needs it again.
					// Its commands may be written off before that.
					r.W.known("helper's lost command", fmt.Sprintf("%s of %s runs for ever, or it does not know the end", id, names[session]))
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
	return open
}

// stoppedWithHelpers reports whether somebody pressed Stop in a conversation
// that has helpers.
func (r *Runner) stoppedWithHelpers(c *Chat) bool {
	return c.File != "" && slices.ContainsFunc(r.Ends, func(e End) bool { return e.Session == c.ID && e.Why == "stopped" }) &&
		len(readHelpers(filepath.Join(strings.TrimSuffix(c.File, ".transcript.jsonl"), "delegates.jsonl"))) > 0
}

// checkCured looks for tools that still fail for want of a disk when that has
// long been well again.
func (r *Runner) checkCured(rec *Record, name string) {
	calls, failed := map[string]string{}, map[string]bool{}
	for _, x := range rec.entries() {
		at := x.At.Sub(r.W.Start)
		for _, c := range x.Calls {
			switch {
			case !c.Result:
				calls[c.ID] = c.Name
			case c.Failed && r.W.hadBadDisk(0, at) && !r.W.hadBadDisk(at-10*time.Second, at) &&
				(strings.Trim(c.Text, `"`) == "" || strings.Contains(c.Text, syscall.EIO.Error()) || strings.Contains(c.Text, syscall.ENOSPC.Error())):
				if tool := calls[c.ID]; !failed[tool] {
					failed[tool] = true
					r.W.fault("stuck", fmt.Sprintf("%s cannot use %s any more, although the disk is well again: %.200s", name, tool, c.Text))
				}
			}
		}
	}
}

// failedRestore matches what a daemon logs when it could not go on with a
// helper because another part of it was busy with that.
var failedRestore = regexp.MustCompile(`^(\S+ \S+) WARN delegate attention failed action="restore delegate attention" .*delegate=(\S+) error=target_busy`)

// checkInsistence looks for helpers that a daemon tried to go on with while the
// helper that called them was itself at work. They have to wait for it: every
// try fails, and people are warned of it.
func (r *Runner) checkInsistence() {
	all := map[string]*helper{}
	for _, c := range r.chats() {
		if c.File != "" {
			maps.Copy(all, readHelpers(filepath.Join(strings.TrimSuffix(c.File, ".transcript.jsonl"), "delegates.jsonl")))
		}
	}
	r.W.logLines(func(line string) {
		m := failedRestore.FindStringSubmatch(line)
		if m == nil || all[m[2]] == nil || all[all[m[2]].parent] == nil {
			return
		}
		at, _ := time.Parse("2006/01/02 15:04:05", m[1])
		if slices.ContainsFunc(all[m[2]].busy, func(b [2]time.Time) bool { return b[0].Truncate(time.Second).Equal(at) }) {
			return // it began by itself at that moment
		}
		boss := all[all[m[2]].parent]
		for _, b := range boss.busy {
			if !at.Before(b[0].Truncate(time.Second)) && (b[1].IsZero() || !at.After(b[1])) {
				r.W.fault("complaint", fmt.Sprintf("a daemon tried to go on with helper %s while helper %s, which it works for, was busy", all[m[2]].name, boss.name))
				return
			}
		}
	})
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

// handedOver matches the answer to a message for a helper that is at work: it
// has the message then.
var handedOver = regexp.MustCompile(`\bsteered\b`)

// sent lists the messages to a helper by the answer that the sender got.
func (rec *Record) sent(to string, answer func(c SavedCall) bool) []string {
	var out []string
	calls := map[string][]string{}
	for _, x := range rec.entries() {
		for _, c := range x.Calls {
			switch {
			case !c.Result && c.Name == "delegate_send" && c.To == to:
				calls[c.ID] = markersIn(c.Says)
			case c.Result && answer(c):
				out = append(out, calls[c.ID]...)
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
