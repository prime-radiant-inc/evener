//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Refusal is a request that the hub answered with an error.
type Refusal struct {
	Method  string  `json:"method"`
	Client  string  `json:"client"`
	Code    int     `json:"code"`
	Info    string  `json:"info,omitempty"`
	Cause   string  `json:"cause,omitempty"`
	Outcome string  `json:"outcome,omitempty"`
	Retry   string  `json:"retry,omitempty"`
	Message string  `json:"message"`
	Thread  string  `json:"thread,omitempty"`
	Answer  bool    `json:"answer,omitempty"` // it carried the answer to a question
	Asked   int64   `json:"asked"`
	At      int64   `json:"at"`
	Quiet   float64 `json:"quiet"` // seconds since something was last broken or repaired
}

// ask is a request that waits for its answer.
type ask struct {
	method, thread string
	answer         bool
	at             int64
	change         *Change
}

// asked remembers what a client asked for on a connection.
func (c *Client) asked(s *socket, data string) {
	var m struct {
		ID     json.Number `json:"id"`
		Method string      `json:"method"`
		Params struct {
			Ref      string `json:"ref"`
			Revision *int64 `json:"expectedAskRevision"`
			Goal     string `json:"objective"`
			Provider string `json:"modelProvider"`
			Model    string `json:"model"`
		} `json:"params"`
	}
	if json.Unmarshal([]byte(data), &m) == nil && m.ID != "" && m.Method != "" {
		c.w.Asked[m.Method]++
		a := ask{m.Method, m.Params.Ref, m.Params.Revision != nil, c.w.Now().Microseconds(), nil}
		switch m.Method {
		case "goal/set":
			a.change = &Change{Ref: a.thread, Kind: "goal", To: m.Params.Goal, Asked: a.at}
		case "thread/model/set":
			a.change = &Change{Ref: a.thread, Kind: "model", To: m.Params.Provider + "/" + m.Params.Model, Asked: a.at}
		}
		if a.change != nil {
			c.w.Changes = append(c.w.Changes, a.change)
		}
		s.asks[m.ID.String()] = a
	}
}

// heeded is a Stop that a daemon has carried out: when it was asked for, and
// when the client heard that it is done.
type heeded struct {
	thread    string
	asked, at int64
}

// heededAt returns when the client heard that a Stop was carried out, or a time
// that never comes.
func (r *Runner) heededAt(e End) int64 {
	at, nearest := int64(math.MaxInt64), int64(math.MaxInt64)
	for _, h := range r.W.heeded {
		// The press is noted once the client has taken it, just after it asked;
		// a client without a connection asks later.
		if _, id, _ := strings.Cut(h.thread, ":"); id == e.Session && h.asked >= e.At-1e6 && max(h.asked-e.At, e.At-h.asked) < nearest {
			at, nearest = h.at, max(h.asked-e.At, e.At-h.asked)
		}
	}
	return at
}

// told notes when any client first heard that a conversation became busy.
func (w *World) told(data []byte) {
	var m struct {
		Params struct {
			Ref    string `json:"ref"`
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	busy := m.Params.Status.Type == "active"
	if busy && !w.busy[m.Params.Ref] {
		w.began[m.Params.Ref] = append(w.began[m.Params.Ref], w.Now().Microseconds())
	}
	w.busy[m.Params.Ref] = busy
}

// answered looks at a message from the hub and notes a refusal.
func (c *Client) answered(s *socket, data []byte) {
	var m struct {
		ID    json.Number `json:"id"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				Info    string `json:"evenerErrorInfo"`
				Cause   string `json:"cause"`
				Outcome string `json:"mutationOutcome"`
				Retry   string `json:"retryDisposition"`
			} `json:"data"`
		} `json:"error"`
	}
	head := data[:min(len(data), 60)]
	if strings.Contains(string(head), `"thread/status/changed"`) {
		c.w.told(data)
	}
	if !strings.Contains(string(head), `"id":`) || json.Unmarshal(data, &m) != nil || m.ID == "" {
		return
	}
	from := s.asks[m.ID.String()]
	delete(s.asks, m.ID.String())
	if from.change != nil {
		from.change.Heard, from.change.Taken = c.w.Now().Microseconds(), m.Error == nil
	}
	if m.Error == nil {
		if from.method == "turn/interrupt" {
			c.w.heeded = append(c.w.heeded, heeded{from.thread, from.at, c.w.Now().Microseconds()})
		}
		return
	}
	e := m.Error
	c.w.Refusals = append(c.w.Refusals, Refusal{Method: from.method, Thread: from.thread, Answer: from.answer, Asked: from.at, Client: c.ID, Code: e.Code, Info: e.Data.Info, Cause: e.Data.Cause,
		Outcome: e.Data.Outcome, Retry: e.Data.Retry, Message: template(e.Message), At: c.w.Now().Microseconds(), Quiet: c.w.quiet()})
}

// quiet returns the seconds since something was last broken or repaired.
func (w *World) quiet() float64 {
	last := time.Duration(0)
	for _, t := range w.troubles {
		last = max(last, min(t.to, w.Now()))
	}
	return (w.Now() - last).Seconds()
}

var (
	variable = regexp.MustCompile(`0[0-9A-Za-z]{21}|[0-9a-f]{8}-[0-9a-f-]{27}|/[\w./\-]+|\d+(\.\d+)?`)
	stamp    = regexp.MustCompile(`^(\d{4}[/-]\d\d[/-]\d\d[T ][\d:.]+Z? ?|time=\S+ )`)
)

// template takes out of a line what differs from run to run.
func template(line string) string {
	return variable.ReplaceAllString(stamp.ReplaceAllString(line, ""), "#")
}

// logged returns what the hub and the daemons wrote to their logs, as
// templates.
func (w *World) logged() []string {
	var files []string
	for _, root := range w.roots() {
		some, _ := filepath.Glob(filepath.Join(root, "home/.local/state/evener/run/logs/*.log"))
		files = append(append(files, some...), filepath.Join(root, "log/hub.log"))
	}
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			if t := template(line); t != "" && !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
	}
	slices.Sort(out)
	return out
}

// wordy lists the requests that carry something a person wrote.
var wordy = []string{"thread/start", "turn/start", "turn/queue", "turn/steer"}

// checkWire looks at the requests with a person's words in them that the hub
// turned down for good. Such words come back to the composer or stay behind as
// a failed message, and nobody is told why.
func (r *Runner) checkWire() {
	w := r.W
	for _, x := range w.Refusals {
		at := time.Duration(x.At) * time.Microsecond
		if x.queueMoved() {
			w.known("the queue moved", fmt.Sprintf("the hub refused %s of %s: %s", x.Method, x.Client, x.Message))
		}
		if !slices.Contains(wordy, x.Method) || x.Retry == "automatic" || x.Info == "mutationOutcomeUnknown" || r.W.hadBadDisk(at-time.Minute, at) {
			continue
		}
		// The other machine may be away: the client keeps the words and says so.
		if strings.HasPrefix(x.Message, "remote hub unavailable") && !r.calm(at, 3*time.Minute, 0) {
			continue
		}
		// A session that did not come up in time leaves the text in the form.
		if x.Method == "thread/start" && x.Info == "actionUnavailable" && !r.calm(at, time.Minute, 0) {
			continue
		}
		what := fmt.Sprintf("the hub refused %s of %s for good: %s (%s)", x.Method, x.Client, x.Message, x.Info)
		if x.Method == "turn/start" && x.Info == "conflict" && (r.together(x) || r.apart(x)) {
			w.known("another turn began", what)
			continue
		}
		w.fault("refused", what)
	}
}

// queueMoved reports whether a steer that takes the waiting messages along was
// turned down because one of them had just been taken by a turn or by somebody
// else, which the person could not know.
func (x Refusal) queueMoved() bool {
	return x.Method == "turn/drainAsSteer" && x.Info == "conflict"
}

// together reports whether a turn began at the moment when x was sent, for
// somebody else's message or for a report of background work, so that the
// person could not know. An answer has its turn to itself.
func (r *Runner) together(x Refusal) bool {
	return !x.Answer && (slices.ContainsFunc(r.W.began[x.Thread], func(at int64) bool {
		return at > x.Asked-1e6 && at < x.At+3e6
	}) || slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return s.Taken && s.Client != x.Client && s.At <= x.At && s.At > x.At-3e6
	}))
}

// complaint matches a log line that tells of a failure.
var complaint = regexp.MustCompile(`(?i)\b(error|fail(ed|ure|s)?|cannot|can't|could not|corrupt(ed)?|invalid|malformed|unreadable|panic|lost|skipp(ed|ing))\b`)

// expected holds complaints that say nothing about saved work.
var expected = regexp.MustCompile(`keepalive ping failed|error: context canceled|committed mutation failed: context canceled|dangling alias|navigation build event=completed|error=target_busy|sshconn: host \S+ state=reconnecting|gave up on its running turn|failed to get reader: .*connection reset by peer`)

// checkLogs reports failures that the hub or a daemon noticed by itself while
// its disk was sound.
func (r *Runner) checkLogs() {
	if r.W.hadBadDisk(0, r.W.Now()) {
		return
	}
	for _, line := range r.W.logged() {
		if complaint.MatchString(line) && !expected.MatchString(line) {
			r.W.fault("complaint", line)
		}
	}
}
