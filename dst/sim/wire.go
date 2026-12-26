//go:build dst

package sim

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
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
	Reason  string  `json:"reason,omitempty"` // what the daemon was doing instead
	Message string  `json:"message"`
	Thread  string  `json:"thread,omitempty"`
	Marker  string  `json:"marker,omitempty"` // of the message that it carried
	Asleep  bool    `json:"asleep,omitempty"` // the program of the conversation was gone, and nobody has tried to start another one
	Answer  bool    `json:"answer,omitempty"` // it carried the answer to a question
	Asked   int64   `json:"asked"`
	First   int64   `json:"first"` // when somebody first asked for the same thing
	At      int64   `json:"at"`
	Quiet   float64 `json:"quiet"` // seconds since something was last broken or repaired

	mutation string // the name that the client gave to what it asked for
}

// ask is a request that waits for its answer.
type ask struct {
	client, method, thread, params string
	answer                         bool
	at                             int64
	first                          int64 // when the same thing was asked for the first time
	set                            *Decision
	errand                         *errand
}

// taking is a steer that took messages out of the queue, as its answer says.
type taking struct {
	mutation string
	boot     int
	markers  []string
}

// takes remembers under which entry of the queue a message waits, and which of
// them a steer took.
func (c *Client) takes(from ask, data []byte) {
	if from.method != "turn/queue" && from.method != "turn/drainAsSteer" {
		return
	}
	var m struct {
		Result struct {
			Receipt struct {
				Mutation string   `json:"clientMutationId"`
				Entries  []string `json:"queueEntryIds"`
			} `json:"receipt"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	x := &taking{mutation: m.Result.Receipt.Mutation, boot: c.Boot}
	for _, id := range m.Result.Receipt.Entries {
		key := from.thread + " " + id
		if from.method == "turn/queue" {
			c.w.waits[key] = markerOf(firstText(from.params))
		} else if marker := c.w.waits[key]; marker != "" {
			x.markers = append(x.markers, marker)
		}
	}
	if len(x.markers) > 0 {
		c.taken = append(c.taken, x)
	}
}

// firstText is the first text of a request that sends a message.
func firstText(params string) string {
	var p struct {
		Input []struct {
			Text string `json:"text"`
		} `json:"input"`
	}
	_ = json.Unmarshal([]byte(params), &p)
	for _, x := range p.Input {
		if x.Text != "" {
			return x.Text
		}
	}
	return ""
}

// errand is a request about a conversation that does more than read it: one
// that stops it, or one that may start its program.
type errand struct {
	thread      string
	stop        bool
	asked, done int64 // done is 0 as long as nobody has heard the answer
}

// reading are the requests that leave a conversation as it is.
var reading = regexp.MustCompile(`(/read|/list|/fetch|/status|/unsubscribe|/seen/set)$`)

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
var setters = map[string][]string{
	"thread/model/set":                  {"model", "model"},
	"thread/reasoning-effort/set":       {"effort", "reasoningEffort"},
	"goal/set":                          {"goal", "objective"},
	"evener/thread/name/set":            {"title", "name"},
	"evener/archive/set":                {"archived", "archived"},
	"evener/favorite/set":               {"favorite", "favorited"},
	"evener/session-pin/assign":         {"section", "sectionName", "sectionId"},
	"evener/session-pin/unpin":          {"section", ""},
	"evener/session/delete":             {"deleted", ""},
	"evener/jobs/stop":                  {"halted", ""},
	"evener/delegate/stop":              {"halted", ""},
	"evener/sandbox/escalation/resolve": {"consent", "approve"},
	"notes/human/set":                   {"note", "note"},
}

// reshaping are the requests that change which conversations there are, or
// which of them run.
var reshaping = []string{"thread/fork", "thread/clear", "thread/shutdown", "evener/thread/forceStop", "evener/session/delete"}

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
	d := &Decision{What: s[0], Of: of[strings.LastIndex(of, ":")+1:], Value: text(s[1:]...), Client: client, Asked: w.Now()}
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
			Mutation string `json:"clientMutationId"`
			Input    []struct {
				Text string `json:"text"`
			} `json:"input"`
		} `json:"-"`
		Raw json.RawMessage `json:"params"`
	}
	if json.Unmarshal([]byte(data), &m) == nil && m.ID != "" && m.Method != "" {
		_ = json.Unmarshal(m.Raw, &m.Params)
		if f := c.w.OnAsk[m.Method]; f != nil {
			f(c, []byte(data))
		}
		now := c.w.Now().Microseconds()
		first, again := c.w.first[m.Params.Mutation]
		if !again {
			first = now
		}
		if m.Params.Mutation != "" {
			c.w.first[m.Params.Mutation] = first
			if !again && len(m.Params.Input) > 0 {
				ref := m.Params.Ref
				if m.Method == "thread/start" {
					ref = "new"
				}
				c.spoke = append(c.spoke, utterance{c.w.Now(), ref})
			}
		}
		a := ask{client: c.ID, method: m.Method, thread: m.Params.Ref, params: string(m.Raw), at: now, first: first, set: c.w.decision(m.Method, c.ID, m.Raw)}
		a.answer = len(m.Params.Input) > 0 && strings.HasPrefix(m.Params.Input[0].Text, "[answers]")
		if a.thread != "" && !reading.MatchString(a.method) {
			a.errand = &errand{thread: a.thread, stop: slices.Contains([]string{"turn/interrupt", "thread/shutdown", "evener/thread/forceStop"}, a.method), asked: now}
			c.w.errands = append(c.w.errands, a.errand)
		}
		s.asks[m.ID.String()] = a
		if slices.Contains(reshaping, m.Method) {
			c.w.unsure = append(c.w.unsure, a)
		}
		if slices.Contains(goingOn, m.Method) {
			c.w.wakes = append(c.w.wakes, a)
		}
		if m.Method == "turn/cancelQueued" {
			c.w.backs = append(c.w.backs, &back{ask: a})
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
	w.busy[m.Params.Ref] = m.Params.Status.Type == "active"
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
			ID  string `json:"threadId"`
			Ref string `json:"ref"`
		} `json:"params"`
	}
	_ = json.Unmarshal(data, &thread)
	if strings.Contains(string(data), `"ask_user"`) || w.put[thread.Params.Ref] != nil {
		w.questioned(data)
	}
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
				Reason  string `json:"lifecycleReason"`
			} `json:"data"`
		} `json:"error"`
	}
	head := data[:min(len(data), 60)]
	for method, f := range c.w.OnTell {
		if strings.Contains(string(head), `"`+method+`"`) {
			f(c, data)
		}
	}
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
	if bytes.Contains(data, []byte(`"eventKind":"warning"`)) {
		c.w.warned(data)
	}
	if n := c.w.repeats; n != nil {
		if m := notice.FindSubmatch(data[:min(len(data), 200)]); m != nil {
			n[c.ID+" "+string(m[1])]++
		}
	}
	c.w.entries(c.ID, data)
	c.taken = slices.DeleteFunc(c.taken, func(x *taking) bool {
		return x.boot != c.Boot || bytes.Contains(data, []byte(x.mutation))
	})
	tail := data[max(len(data)-40, 0):] // where an older hub writes the number
	if !bytes.Contains(head, []byte(`"id":`)) && !bytes.Contains(tail, []byte(`"id":`)) || json.Unmarshal(data, &m) != nil || m.ID == "" {
		return
	}
	from := s.asks[m.ID.String()]
	delete(s.asks, m.ID.String())
	c.w.took(from)
	if from.errand != nil {
		from.errand.done = c.w.Now().Microseconds()
	}
	if m.Error == nil {
		if bytes.Contains(data, []byte(`"pendingEscalations":[{`)) { // a client that comes later hears of the request this way
			var x struct {
				Result json.RawMessage `json:"result"`
			}
			_ = json.Unmarshal(data, &x)
			for _, q := range requests(x.Result) {
				if _, ok := c.w.Requests[q.ID]; !ok {
					c.w.Requests[q.ID] = q
				}
			}
		}
		c.joined = true
		c.takes(from, data)
		if slices.Contains(wordy, from.method) {
			for _, marker := range markersIn(from.params) {
				if _, again := c.w.agreed[marker]; !again {
					c.w.agreed[marker] = c.w.Now().Microseconds()
				}
			}
		}
		if from.method == "turn/interrupt" {
			c.w.heeded = append(c.w.heeded, heeded{from.thread, from.at, c.w.Now().Microseconds()})
		}
		if from.answer {
			c.w.replies = append(c.w.replies, from)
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
	c.failed[from.method] = c.w.Now()
	e := m.Error
	if e.Data.Outcome != "unknown" && e.Data.Info != "mutationOutcomeUnknown" {
		if from.set != nil {
			from.set.No = e.Data.Info != "sessionUnavailable" // a daemon that died may have done it before
		}
		c.w.unsure = slices.DeleteFunc(c.w.unsure, func(x ask) bool { return x == from })
		for _, b := range c.w.backs {
			b.stays = b.stays || b.ask == from
		}
	}
	var named struct {
		ID string `json:"clientMutationId"`
	}
	_ = json.Unmarshal([]byte(from.params), &named)
	c.w.Refusals = append(c.w.Refusals, Refusal{Method: from.method, Thread: from.thread, Answer: from.answer, Asked: from.at, First: from.first, Client: c.ID, Code: e.Code, Info: e.Data.Info, Cause: e.Data.Cause,
		Outcome: e.Data.Outcome, Retry: e.Data.Retry, Reason: e.Data.Reason, Message: template(e.Message), Marker: strings.Join(markersIn(from.params), " "), Asleep: c.w.asleep != nil && c.w.asleep(from.thread, from.at), At: c.w.Now().Microseconds(), Quiet: c.w.quiet(), mutation: named.ID})
}

// back is the request to take a waiting message out of the queue.
type back struct {
	ask
	stays bool // the hub said that it does not come back
}

// telling is one entry of a conversation, as some client was told it.
type telling struct {
	by     string
	fields map[string]any
}

// entries compares what clients are told about the entries of conversations.
// Whoever is told of an entry when it is saved, and whoever reads it later
// from the same recording, hears the same of the same version of it. A notice
// says what kind of thing happened: a client decides from that whether and how
// to show it.
func (w *World) entries(by string, data []byte) {
	const notice = "systemMessage"
	if !bytes.Contains(data, []byte(`"transcriptKey"`)) && !bytes.Contains(data, []byte(`"`+notice+`"`)) {
		return
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return
	}
	recording := ""
	var walk func(v any, f func(o map[string]any))
	walk = func(v any, f func(o map[string]any)) {
		switch v := v.(type) {
		case map[string]any:
			f(v)
			for _, k := range slices.Sorted(maps.Keys(v)) {
				walk(v[k], f)
			}
		case []any:
			for _, x := range v {
				walk(x, f)
			}
		}
	}
	walk(m, func(o map[string]any) { recording = cmp.Or(recording, text(o["incarnation"])) })
	walk(m, func(o map[string]any) {
		if id := text(o["id"]); o["type"] == notice && text(o["eventKind"]) == "" && !strings.HasPrefix(id, "item_goal_continuation_") && !w.unnamed[id] {
			w.unnamed[id] = true
			w.fault("disagree", fmt.Sprintf("nothing says what kind of notice %q (%.100q) is", text(o["description"]), text(o["text"])))
		}
		key, version := text(o["transcriptKey"]), o["version"]
		if recording == "" || key == "" || version == nil {
			return
		}
		key = fmt.Sprint(recording, " ", key, " ", version)
		was, again := w.said[key]
		if !again {
			w.said[key] = telling{by, o}
			return
		}
		short := was.fields["bodyOmitted"] == true || o["bodyOmitted"] == true
		mixed := (was.fields["outlineMeta"] == nil) != (o["outlineMeta"] == nil)
		all := maps.Clone(was.fields)
		maps.Copy(all, o)
		for _, k := range slices.Sorted(maps.Keys(all)) {
			switch k {
			case "bodyOmitted", "bodyBytes", "fetchCursor", "outlineMeta": // how much of the entry this message carries
				continue
			case "output", "text", "argumentsJson", "raw":
				if short {
					continue
				}
			case "exitCode": // an outline says it of commands of which the record itself does not
				if mixed && (was.fields[k] == nil || o[k] == nil) {
					continue
				}
			}
			if a, b := was.fields[k], o[k]; !reflect.DeepEqual(a, b) {
				what := fmt.Sprintf("%s was told that %s of a %s is %.80q, and %s that it is %.80q", was.by, k, text(o["type"]), fmt.Sprint(a), by, fmt.Sprint(b))
				w.fault("disagree", what)
				return
			}
		}
	})
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// patience is how long people wait for an answer before they think that
// something hangs.
const patience = 15 * time.Second

// late is a request that had no answer for longer than that.
type late struct {
	ask
	until time.Duration
}

// took notes a request that was answered late.
func (w *World) took(x ask) {
	if w.Now()-time.Duration(x.at)*time.Microsecond > patience {
		w.late = append(w.late, late{x, w.Now()})
	}
}

// checkPatience reports the requests that waited, or still wait, for longer
// than people do, counted from when all was well again. Whoever answers for
// somebody else must notice that nothing will come from there.
func (r *Runner) checkPatience() {
	w := r.W
	all := slices.Clone(w.Clients)
	if r.peer != nil {
		all = append(all, r.peer)
	}
	for _, c := range all {
		for _, s := range c.conns {
			for _, x := range s.asks {
				w.took(x)
			}
		}
	}
	slices.SortFunc(w.late, func(a, b late) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.client, b.client), cmp.Compare(a.method, b.method))
	})
	for _, x := range w.late {
		from := time.Duration(x.at) * time.Microsecond
		for _, t := range w.troubles {
			if t.from < x.until {
				from = max(from, min(t.to, x.until))
			}
		}
		if wait := x.until - from; wait > patience {
			w.fault("stuck", fmt.Sprintf("%s waited %v for the answer to %s", x.client, wait.Round(time.Second), x.method))
		}
	}
}

// warned notes what sessions warn the people of who look at them.
func (w *World) warned(data []byte) {
	var walk func(x any)
	walk = func(x any) {
		switch x := x.(type) {
		case []any:
			for _, y := range x {
				walk(y)
			}
		case map[string]any:
			if text, _ := x["text"].(string); x["eventKind"] == "warning" && w.Warned[template(text)] == 0 {
				w.Warned[template(text)] = w.Now()
			}
			for _, k := range slices.Sorted(maps.Keys(x)) {
				walk(x[k])
			}
		}
	}
	var frame any
	if json.Unmarshal(data, &frame) == nil {
		walk(frame)
	}
}

// notice finds the method of a message that asks for no answer.
var notice = regexp.MustCompile(`"method":"([\w./\-]+)"`)

// letDown reports whether a request whose method begins so failed within
// the given time, or has waited so long that the client gave it up.
func (c *Client) letDown(method string, within time.Duration) bool {
	now := c.w.Now()
	for m, at := range c.failed {
		if strings.HasPrefix(m, method) && now-at < within {
			return true
		}
	}
	for _, s := range c.conns {
		for _, a := range s.asks {
			if strings.HasPrefix(a.method, method) && now.Microseconds()-a.at > 25e6 {
				return true
			}
		}
	}
	return false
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
	var out []string
	w.logLines(func(line string) {
		if t := template(line); t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	})
	slices.Sort(out)
	return out
}

// logLines calls f for every line in the logs of hubs and daemons.
func (w *World) logLines(f func(line string)) {
	for _, root := range w.roots() {
		files, _ := filepath.Glob(filepath.Join(root, "home/.local/state/evener/run/logs/*.log"))
		for _, name := range append(files, filepath.Join(root, "log/hub.log")) {
			b, _ := os.ReadFile(name)
			for line := range strings.SplitSeq(string(b), "\n") {
				f(line)
			}
		}
	}
}

// wordy lists the requests that carry something a person wrote.
var wordy = []string{"thread/start", "turn/start", "turn/queue", "turn/steer"}

// onlyClients reports whether nothing but clients and their connections had to
// do with a request that somebody made for the first time at from, and whose
// last answer came at to. The hub sees a new daemon through its first seconds;
// what becomes of it later says nothing about them.
func (r *Runner) onlyClients(from, to int64) bool {
	return !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool {
		before, after := from-10e6, to
		if t.daemon {
			before, after = from-60e6, from+10e6
		}
		return t.client == nil && t.to.Microseconds() > before && t.from.Microseconds() < after
	})
}

// checkWire looks at the requests with a person's words in them that the hub
// turned down for good. Such words come back to the composer or stay behind as
// a failed message, and nobody is told why.
func (r *Runner) checkWire() {
	w := r.W
	for _, x := range w.Refusals {
		at := time.Duration(x.At) * time.Microsecond
		if r.versions != nil && x.mutation != "" && r.versions.declined[x.mutation] { // an older daemon does that; nothing may get lost by it
			w.known("refused by an older version", fmt.Sprintf("%s of %s: %s", x.Method, x.Client, x.Message))
			continue
		}
		if x.Method == "turn/drainAsSteer" && x.Info == "conflict" && r.client(x.Client) != nil { // it acts on what waits when it arrives
			w.fault("refused", fmt.Sprintf("the hub refused %s of %s: %s", x.Method, x.Client, x.Message))
		}
		// Once a daemon is certain to end, the hub can wait for that and start
		// another. Before, it may still change its mind.
		if (x.Method == "turn/start" || x.Method == "turn/queue") && (x.Reason == "retiring" || strings.HasSuffix(x.Message, "while retiring")) && x.Quiet > 10 {
			w.fault("refused", fmt.Sprintf("the hub refused %s of %s because the program of the conversation was about to end", x.Method, x.Client))
			continue
		}
		if r.metForce(x) {
			continue
		}
		// Who asked can go away and come back: the hub does what it took on all
		// the same, and knows how that ended.
		if slices.Contains(wordy, x.Method) && x.Retry != "automatic" && (x.Outcome == "unknown" || x.Info == "mutationOutcomeUnknown") && r.onlyClients(x.First, x.At) {
			w.fault("uncertain", fmt.Sprintf("the hub does not know what became of %s of %s, though nothing but connections of clients broke: %s", x.Method, x.Client, x.Message))
			continue
		}
		// A message to a conversation without a program wakes it. Asking again
		// does not help where the hub does nothing about it.
		if x.Asleep && x.Method != "thread/start" && slices.Contains(wordy, x.Method) && x.Info == "sessionUnavailable" && !r.W.hadBadDisk(at-time.Minute, at) {
			w.fault("refused", fmt.Sprintf("the hub refused %s of %s and did not start the conversation, which had no program: %s", x.Method, x.Client, x.Message))
			continue
		}
		if !slices.Contains(wordy, x.Method) || x.Retry == "automatic" || x.Info == "mutationOutcomeUnknown" || r.W.hadBadDisk(at-time.Minute, at) {
			continue
		}
		if r.deleted(r.about(x)) { // somebody else did that
			continue
		}
		// The other machine may be away: the client keeps the words and says so.
		if strings.HasPrefix(x.Message, "remote hub unavailable") && !r.calm(at, 3*time.Minute, 0) {
			continue
		}
		what := fmt.Sprintf("the hub refused %s of %s for good: %s (%s)", x.Method, x.Client, x.Message, x.Info)
		// A session that did not come up in time, or whose daemon died at once,
		// leaves the text in the form.
		if x.Method == "thread/start" && (x.Info == "actionUnavailable" || x.Info == "sessionUnavailable" || x.Info == "hubLaunch") && !r.calm(at, time.Minute, 0) {
			w.known("no session came up", what)
			continue
		}
		if x.Info == "actionUnavailable" && strings.HasPrefix(x.Message, "cannot verify daemon ownership") && x.Quiet < 10 {
			w.known("nobody answers", what) // the hub does not know whether the daemon still lives
			continue
		}
		// The hub stopped in the middle and says nothing of the message, so the
		// client holds it and asks again under the same name.
		if x.Outcome == "" && x.Message == "context canceled" {
			continue
		}
		// Nothing is queued while a Stop is being carried out.
		if x.Method == "turn/queue" && x.Info == "conflict" && strings.HasSuffix(x.Message, "turn interrupt is pending") && r.midStop(x) {
			continue
		}
		if x.Info == "conflict" && r.clearedAfter(x, x.Asked) {
			w.known("cleared meanwhile", what)
			continue
		}
		if typed := r.typedAt(x); x.Info == "conflict" && typed < x.Asked && r.clearedAfter(x, typed) {
			r.stale = append(r.stale, staleSend{x, what})
			continue
		}
		// docs/product/session-input.md: a question takes one reply. Tabs of one
		// browser deliver each other's words, so the first tab may hear it about
		// the reply of the second.
		if x.Answer && x.Info == "conflict" && slices.ContainsFunc(w.Refusals, func(y Refusal) bool {
			return y.Answer && y.mutation == x.mutation && r.repliedBefore(y)
		}) {
			continue
		}
		w.fault("refused", what)
	}
}

// idleStops looks for a Stop that stands in the conversation as failed although
// nothing ran any more that it could end: what the person wanted is true.
func (r *Runner) idleStops(c *Client, rows []Row) {
	for _, x := range r.W.Refusals {
		if x.Client != c.ID || x.Method != "turn/interrupt" || x.Info != "turnNotRunning" || x.mutation == "" || r.complained[x.mutation] {
			continue
		}
		if slices.ContainsFunc(rows, func(row Row) bool { return row.State == "failed" && strings.HasSuffix(row.Key, x.mutation) }) {
			r.W.fault("complaint", fmt.Sprintf("%s shows a Stop as failed, but nothing ran that it could end: %s", c.ID, x.Message))
			r.complained[x.mutation] = true
		}
	}
}

// repliedBefore reports whether the question that x was meant to answer had
// its one reply: a message or a reply that somebody else sent after it stood.
// A client sees what it sent itself and takes the question away; the program
// sends without looking. A message that was sent before the question can also
// run after it, and then there is no question any more.
func (r *Runner) repliedBefore(x Refusal) bool {
	chat := r.chatOf(x.Thread)
	if chat == nil {
		return false
	}
	asked, by, ran := int64(-1), "", false
	for _, c := range r.W.Provider.Calls {
		switch {
		case c.Session != chat.ID || c.Side:
		case c.Did == "ask" && c.Done && c.Ended <= x.At:
			asked, by, ran = c.Ended, c.Marker, false
		case c.At <= x.At && c.Marker != by && !c.notice:
			ran = true
		}
	}
	return asked >= 0 && (ran || slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return s.Chat == chat.Slot && s.Taken && (s.Client != x.Client || x.Client == "peer") && s.At > asked && s.At <= x.At
	}) || slices.ContainsFunc(r.W.replies, func(y ask) bool {
		return y.thread == x.Thread && y.client != x.Client && y.at > asked && y.at <= x.At
	}))
}

// about is the conversation that a request was for. One that starts a
// conversation does not name it: it is the one that its words began.
func (r *Runner) about(x Refusal) string {
	if x.Method == "thread/start" {
		for _, s := range r.Sent {
			if c := r.Chats[s.Chat]; c != nil && slices.Contains(strings.Fields(x.Marker), s.Marker) {
				return c.ID
			}
		}
	}
	return x.Thread[strings.LastIndex(x.Thread, ":")+1:]
}

// midStop reports whether x was under way while somebody's Stop of the
// conversation was carried out. One whose answer got lost takes a few seconds.
func (r *Runner) midStop(x Refusal) bool {
	_, id, _ := strings.Cut(x.Thread, ":")
	return slices.ContainsFunc(r.Ends, func(e End) bool {
		return e.Why == "stopped" && e.Session == id && e.At <= x.At && min(r.heededAt(e), e.At+10e6) >= x.Asked
	})
}

// staleSend is a message that waited in its client until the conversation that it
// was typed for had been cleared, and what is wrong unless its words are still there.
type staleSend struct {
	refusal Refusal
	what    string
}

// checkStale finds such messages whose words the client that they were typed on
// does not offer to its person any more. offered are the messages that each
// client shows as waiting or has in its composer, and those of its person that
// were saved or taken back since.
func (r *Runner) checkStale(offered map[string][]string) {
	for _, x := range r.stale {
		markers := strings.Fields(x.refusal.Marker)
		if len(markers) > 0 && !slices.ContainsFunc(markers, func(m string) bool { return !slices.Contains(offered[x.refusal.Client], m) }) {
			r.W.known("cleared meanwhile", x.what)
		} else {
			r.W.fault("refused", x.what+", and "+x.refusal.Client+" does not offer the words any more")
		}
	}
}

// typedAt is when the first words of x were typed, or when it was sent.
func (r *Runner) typedAt(x Refusal) int64 {
	at := x.Asked
	for _, s := range r.Sent {
		if s.Client == x.Client && slices.Contains(strings.Fields(x.Marker), s.Marker) {
			at = min(at, s.At)
		}
	}
	return at
}

// clearedAfter reports whether somebody cleared the conversation while x was on
// its way, or shortly before since, so that the person could not know.
func (r *Runner) clearedAfter(x Refusal, since int64) bool {
	from := since - 3e6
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

// unknowable reports whether the hub told a client that the outcome of a
// message with one of these markers is unknown.
func (r *Runner) unknowable(client string, markers []string) bool {
	return slices.ContainsFunc(r.W.Refusals, func(x Refusal) bool {
		return x.Client == client && x.Info == "mutationOutcomeUnknown" &&
			slices.ContainsFunc(strings.Fields(x.Marker), func(m string) bool { return slices.Contains(markers, m) })
	})
}

// complaint matches a log line that tells of a failure.
var complaint = regexp.MustCompile(`(?i)\b(error|fail(ed|ure|s)?|cannot|can't|could not|corrupt(ed)?|invalid|malformed|unreadable|panic|lost|skipp(ed|ing))\b`)

// expected holds complaints that say nothing about saved work.
var expected = regexp.MustCompile(`host protocol incompatible|a crashed session stays stopped .*keep dying|keepalive ping failed|error(: |="?)context canceled|^context canceled$|committed mutation failed: context canceled|Could not attach live updates to the started session .*context canceled|plugin gc: .*: context canceled$|session log record too large|dangling alias|navigation build event=completed|error=target_busy|sshconn: host \S+ state=reconnecting|gave up on its running turn|^Summary failed for \S.*: cancelled$|no hub at \S+ failed to WebSocket dial: .*timeout|Summary failed .*kind\\?":\\?"cancelled|failed to (get reader|write msg): .*(connection reset by peer|broken pipe)|HTTP # \((not_found|invalid_request)\)`)

// triesAgain matches what the hub writes when it could not restart a session and
// will try again.
var triesAgain = regexp.MustCompile(`a crashed session could not be restarted; the hub goes on trying .*session="?([^\s"]+)`)

// down reports whether the conversation's last daemon died and none came after.
func (c *Chat) down() bool {
	return c.Gone == "" && len(c.daemons) > 0 && c.daemons[len(c.daemons)-1].WaitStatus != 0
}

// checkLogs reports failures that the hub or a daemon noticed by itself while
// its disk was sound: what it wrote to its log and what it warned people of.
func (r *Runner) checkLogs() {
	if r.W.hadBadDisk(0, r.W.Now()) {
		return
	}
	bad := func(text string) bool {
		return complaint.MatchString(text) && !expected.MatchString(text) &&
			!slices.ContainsFunc(r.excuses, func(e *regexp.Regexp) bool { return e.MatchString(text) })
	}
	down := map[string]bool{} // failed attempts to restart a session that has not come back
	r.W.logLines(func(line string) {
		if m := triesAgain.FindStringSubmatch(line); m != nil && slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.ID == m[1] && c.down() }) {
			down[template(line)] = true
		}
	})
	for _, line := range r.W.logged() {
		if triesAgain.MatchString(line) && !down[line] {
			continue // the hub tried again, and the session is back
		}
		if strings.Contains(line, "summary_failure=") && strings.Contains(line, "cancelled") {
			// docs/product/lifecycles.md: it goes on without the client that asked for it.
			if !slices.ContainsFunc(r.Ends, func(e End) bool { return e.Why != "died" }) && !slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.Gone != "" }) {
				r.W.fault("lost", "a compaction was cancelled, though nobody stopped it: "+line)
			}
			continue
		}
		if bad(line) {
			r.W.fault("complaint", line)
		}
	}
	for _, text := range slices.Sorted(maps.Keys(r.W.Warned)) {
		if bad(text) {
			r.W.fault("complaint", "a session warned its people: "+text)
		}
	}
}
