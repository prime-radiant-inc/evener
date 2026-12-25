//go:build dst

package sim

import (
	"bytes"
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
	client, method, thread, params string
	answer                         bool
	at                             int64
	set                            *Decision
}

// Decision is something about a conversation that a person has set.
type Decision struct {
	What   string        `json:"what"`
	Of     string        `json:"of"` // the session
	Value  string        `json:"value"`
	Client string        `json:"client"`
	Asked  time.Duration `json:"asked"`
	At     time.Duration `json:"at"` // when the hub agreed; 0 while nobody knows
	No     bool          `json:"no"` // the hub refused it
}

// setters are the requests that set something, with what they set and the
// names of its value among their parameters.
var setters = map[string][2]string{
	"thread/model/set":                  {"model", "model"},
	"thread/reasoning-effort/set":       {"effort", "reasoningEffort"},
	"goal/set":                          {"goal", "objective"},
	"evener/thread/name/set":            {"title", "name"},
	"evener/archive/set":                {"archived", "archived"},
	"evener/favorite/set":               {"favorite", "favorited"},
	"evener/session-pin/assign":         {"section", "sectionName"},
	"evener/session-pin/unpin":          {"section", ""},
	"evener/session/delete":             {"deleted", ""},
	"evener/jobs/stop":                  {"halted", ""},
	"evener/delegate/stop":              {"halted", ""},
	"evener/sandbox/escalation/resolve": {"consent", "approve"},
	"notes/human/set":                   {"note", "note"},
}

// reshaping are the requests that change which conversations there are, or
// which of them run.
var reshaping = []string{"thread/fork", "thread/clear", "thread/shutdown", "evener/session/delete"}

// decision reads what a request sets.
func (w *World) decision(method, client string, params json.RawMessage) *Decision {
	s, ok := setters[method]
	if !ok {
		return nil
	}
	var p map[string]any
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	text := func(names ...string) string {
		for _, n := range names {
			if v, ok := p[n]; ok {
				return fmt.Sprint(v)
			}
		}
		return ""
	}
	if kind := text("kind"); kind != "" && kind != "session" {
		return nil
	}
	if job, ok := p["job"].(map[string]any); ok {
		p = job
	}
	of := text("escalationId", "jobId", "delegateId", "ref", "sessionRef", "id")
	d := &Decision{What: s[0], Of: of[strings.LastIndex(of, ":")+1:], Value: text(s[1]), Client: client, Asked: w.Now()}
	if w.Serves != nil && slices.Contains([]string{"model", "effort", "goal"}, d.What) {
		d.Of = w.Serves(of) // the address of a conversation outlives a Clear, what is picked for it does not
	}
	w.Decided = append(w.Decided, d)
	return d
}

// decided returns what was set last of a session. There is nothing to rely on
// if two people set different things at the same time, or if a client never
// learned whether the hub agreed.
func (w *World) decided(what, of string) *Decision {
	var last *Decision
	for _, d := range w.Decided {
		if d.What == what && d.Of == of && d.At > 0 && (last == nil || d.At > last.At) {
			last = d
		}
	}
	for _, d := range w.Decided {
		if last != nil && d.What == what && d.Of == of && !d.No && d.Value != last.Value && (d.At == 0 || d.At > last.Asked) {
			return nil
		}
	}
	return last
}

// asked remembers what a client asked for on a connection.
func (c *Client) asked(s *socket, data string) {
	var m struct {
		ID     json.Number `json:"id"`
		Method string      `json:"method"`
		Params struct {
			Ref      string `json:"ref"`
			Revision *int64 `json:"expectedAskRevision"`
		} `json:"-"`
		Raw json.RawMessage `json:"params"`
	}
	if json.Unmarshal([]byte(data), &m) == nil && m.ID != "" && m.Method != "" {
		_ = json.Unmarshal(m.Raw, &m.Params)
		a := ask{c.ID, m.Method, m.Params.Ref, string(m.Raw), m.Params.Revision != nil, c.w.Now().Microseconds(), c.w.decision(m.Method, c.ID, m.Raw)}
		s.asks[m.ID.String()] = a
		if slices.Contains(reshaping, m.Method) {
			c.w.unsure = append(c.w.unsure, a)
		}
		c.w.Asked[m.Method]++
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
	for _, h := range r.W.heeded {
		if _, id, _ := strings.Cut(h.thread, ":"); id == e.Session && h.asked >= e.At-1e6 {
			return h.at
		}
	}
	return math.MaxInt64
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

// said finds the model's words and calls in a record or in a message that
// carries records.
var said = regexp.MustCompile(`[md][0-9]+\.[0-9]+#[0-9]+|call_[md][0-9]+(?:_[0-9]+){3}`)

// goalState finds a goal and what became of it in a message from the hub.
var goalState = regexp.MustCompile(`"goal":\{[^{}]*?"objective":"(g[0-9]+) [^"]*"[^{}]*?"status":"(\w+)"`)

// Shown is something that a client was told is recorded.
type Shown struct {
	By string
	In string // the conversation
	At time.Duration
}

// recorded notes what a client was told is part of a conversation's record.
func (w *World) recorded(c *Client, data []byte) {
	var thread struct {
		Params struct {
			ID string `json:"threadId"`
		} `json:"params"`
	}
	_ = json.Unmarshal(data, &thread)
	for _, m := range said.FindAll(data, -1) {
		if _, ok := w.Recorded[string(m)]; !ok {
			w.Recorded[string(m)] = Shown{c.ID, thread.Params.ID, w.Now()}
		}
	}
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
	switch {
	case strings.Contains(string(head), `"thread/status/changed"`):
		c.w.told(data)
	case strings.Contains(string(head), `"history/updated"`):
		c.w.recorded(c, data)
	}
	if m := goalState.FindSubmatch(data); m != nil && string(m[2]) != "active" {
		c.w.ended[string(m[1])] = true
	}
	if strings.Contains(string(head), `"evener/sandbox/escalation/requested"`) {
		var x struct {
			Params request `json:"params"`
		}
		_ = json.Unmarshal(data, &x)
		c.w.Requests[x.Params.ID] = x.Params
	}
	if _, rest, _ := bytes.Cut(data, []byte(`"pendingEscalations":`)); len(rest) > 0 { // who connects later reads of them
		var open []request
		_ = json.NewDecoder(bytes.NewReader(rest)).Decode(&open)
		for _, x := range open {
			c.w.Requests[x.ID] = x
		}
	}
	if !strings.Contains(string(head), `"id":`) || json.Unmarshal(data, &m) != nil || m.ID == "" {
		return
	}
	from := s.asks[m.ID.String()]
	delete(s.asks, m.ID.String())
	if m.Error == nil {
		if from.method == "turn/interrupt" {
			c.w.heeded = append(c.w.heeded, heeded{from.thread, from.at, c.w.Now().Microseconds()})
		}
		if from.set != nil {
			from.set.At = c.w.Now()
		}
		if slices.Contains(reshaping, from.method) {
			var m struct {
				Result json.RawMessage `json:"result"`
			}
			_ = json.Unmarshal(data, &m)
			c.w.After(0, func() { c.w.OnReply(from, m.Result) })
		}
		// A Clear whose own answer was lost is known from the next answer that names the session of this address;
		// that to a Fork names the copy.
		if i := slices.IndexFunc(c.w.unsure, func(x ask) bool {
			return x.method == "thread/clear" && x.thread == from.thread && from.method != "thread/fork"
		}); i >= 0 && from.method != "thread/clear" {
			var m struct {
				Result json.RawMessage `json:"result"`
			}
			lost := c.w.unsure[i]
			_ = json.Unmarshal(data, &m)
			c.w.After(0, func() { c.w.OnTold(lost, m.Result) })
		}
		return
	}
	e := m.Error
	if e.Data.Outcome != "unknown" && e.Data.Info != "mutationOutcomeUnknown" {
		if from.set != nil {
			from.set.No = true
		}
		c.w.unsure = slices.DeleteFunc(c.w.unsure, func(x ask) bool { return x == from })
	}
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
		if r.deleted(x.Thread[strings.LastIndex(x.Thread, ":")+1:]) { // somebody else did that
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
		if x.Info == "conflict" && r.clearedAt(x) {
			w.known("cleared meanwhile", what)
			continue
		}
		w.fault("refused", what)
	}
}

// clearedAt reports whether somebody cleared the conversation at the moment
// when x was sent, so that the person could not know.
func (r *Runner) clearedAt(x Refusal) bool {
	from := x.Asked - 3e6
	for _, t := range r.W.troubles { // the hub or the client was away, and the client was told nothing
		if t.to.Microseconds() > x.Asked-10e6 && t.from.Microseconds() < x.Asked {
			from = min(from, t.from.Microseconds()-3e6)
		}
	}
	return slices.ContainsFunc(r.chats(), func(c *Chat) bool {
		at := c.Born.Microseconds()
		if c.undone && r.refOf(c) == x.Thread { // the client knows the conversation that a crash took back
			return true
		}
		return c.Gone == "cleared" && r.refOf(r.Chats[c.Of]) == x.Thread && at > from && at < x.At+1e6
	})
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
	near := func(at int64) bool { return at > x.Asked-1e6 && at < x.At+3e6 }
	return !x.Answer && (slices.ContainsFunc(r.W.began[x.Thread], near) || slices.ContainsFunc(r.W.Provider.Calls, func(c *Call) bool {
		return !c.Side && strings.HasSuffix(x.Thread, ":"+c.Session) && near(c.At) // no client may have heard of a short turn
	}) || slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return s.Taken && s.Client != x.Client && s.At <= x.At && s.At > x.At-3e6
	}))
}

// complaint matches a log line that tells of a failure.
var complaint = regexp.MustCompile(`(?i)\b(error|fail(ed|ure|s)?|cannot|can't|could not|corrupt(ed)?|invalid|malformed|unreadable|panic|lost|skipp(ed|ing))\b`)

// expected holds complaints that say nothing about saved work.
var expected = regexp.MustCompile(`host protocol incompatible|keepalive ping failed|error: context canceled|committed mutation failed: context canceled|dangling alias|navigation build event=completed|error=target_busy|sshconn: host \S+ state=reconnecting|gave up on its running turn|failed to get reader: .*connection reset by peer|failed to write msg: .*(broken pipe|connection reset by peer)|Could not attach live updates to the started session .*context canceled|HTTP # \((not_found|invalid_request)\)`)

// checkLogs reports failures that the hub or a daemon noticed by itself while
// its disk was sound.
func (r *Runner) checkLogs() {
	if r.W.hadBadDisk(0, r.W.Now()) {
		return
	}
	for _, line := range r.W.logged() {
		if strings.Contains(line, "summary_failure=") && strings.Contains(line, "cancelled") {
			r.W.known("compaction ends with its client", line)
			continue
		}
		if complaint.MatchString(line) && !expected.MatchString(line) {
			r.W.fault("complaint", line)
		}
	}
}
