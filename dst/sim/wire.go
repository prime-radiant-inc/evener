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
	At      int64   `json:"at"`
	Quiet   float64 `json:"quiet"` // seconds since something was last broken or repaired
}

// asked remembers what a client asked for on a connection.
func (s *socket) asked(data string) {
	var m struct {
		ID     json.Number `json:"id"`
		Method string      `json:"method"`
	}
	if json.Unmarshal([]byte(data), &m) == nil && m.ID != "" && m.Method != "" {
		s.methods[m.ID.String()] = m.Method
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
	if !strings.Contains(string(head), `"id":`) || json.Unmarshal(data, &m) != nil || m.ID == "" {
		return
	}
	method := s.methods[m.ID.String()]
	delete(s.methods, m.ID.String())
	if m.Error == nil {
		return
	}
	e := m.Error
	c.w.Refusals = append(c.w.Refusals, Refusal{Method: method, Client: c.ID, Code: e.Code, Info: e.Data.Info, Cause: e.Data.Cause,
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
	files, _ := filepath.Glob(w.path("home/.local/state/evener/run/logs/*.log"))
	files = append(files, w.path("log/hub.log"))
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
		if !slices.Contains(wordy, x.Method) || x.Retry == "automatic" || x.Info == "mutationOutcomeUnknown" || r.hadBadDisk(at-time.Minute, at) {
			continue
		}
		what := fmt.Sprintf("the hub refused %s of %s for good: %s (%s)", x.Method, x.Client, x.Message, x.Info)
		if x.Method == "turn/start" && x.Info == "conflict" && r.together(x) {
			w.known("two senders", what)
			continue
		}
		w.fault("refused", what)
	}
}

// together reports whether another client sent something just before x was
// refused: only one of two messages sent at the same moment starts a turn.
func (r *Runner) together(x Refusal) bool {
	return slices.ContainsFunc(r.Sent, func(s *Submission) bool {
		return s.Taken && s.Client != x.Client && s.At <= x.At && s.At > x.At-3e6
	})
}

// complaint matches a log line that tells of a failure.
var complaint = regexp.MustCompile(`(?i)\b(error|fail(ed|ure|s)?|cannot|can't|could not|corrupt(ed)?|invalid|malformed|unreadable|panic|lost|skipp(ed|ing))\b`)

// expected holds complaints that say nothing about saved work.
var expected = regexp.MustCompile(`keepalive ping failed|error: context canceled|dangling alias|navigation build event=completed`)

// checkLogs reports failures that the hub or a daemon noticed by itself while
// its disk was sound.
func (r *Runner) checkLogs() {
	if r.hadBadDisk(0, r.W.Now()) {
		return
	}
	for _, line := range r.W.logged() {
		if complaint.MatchString(line) && !expected.MatchString(line) {
			r.W.fault("complaint", line)
		}
	}
}
