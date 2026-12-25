//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// perChat are the parts of a client that depend on the open conversation; the
// other parts say the same whichever is open.
var perChat = []string{"session", "transcript", "overview"}

// survey opens everything there is to open in every web and Expo client that
// shows the conversation, and compares what a person would read there with an
// unused client. The iPhone host has no pages to open.
//
// A daemon that ends meanwhile, as one without work does after a while, shows
// its end only to the clients that look later, and a page may show what it
// still waits for with no more than a mark in its text. So whoever finds a
// difference looks once more: a real one is there to stay.
func (r *Runner) survey(chat *Chat, whole bool) {
	first := r.compareSurveys(chat, r.surveyOnce(chat, whole))
	if len(first) == 0 || r.W.stopped() {
		return
	}
	r.W.Run(10*time.Second, nil)
	for _, d := range r.compareSurveys(chat, r.surveyOnce(chat, whole)) {
		if slices.ContainsFunc(first, func(x difference) bool { return x.client == d.client && x.region == d.region }) {
			r.W.fault("disagree", fmt.Sprintf("%s, chat %d open: %q of a fresh client and of this one: %s", d.client, chat.Slot, d.region, d.what))
		}
	}
}

type difference struct{ client, region, what string }

func (r *Runner) surveyOnce(chat *Chat, whole bool) map[string]map[string][]string {
	w := r.W
	ended := map[*Client]bool{}
	var asked []*Client
	action := map[string]any{"do": "survey"}
	if !whole {
		action["of"] = perChat
	}
	for _, c := range w.Clients {
		if c.Host.Kind == "ios" {
			continue
		}
		taken, why := r.actThen(c, action, func(taken bool, why string) {
			ended[c] = true
			if !taken {
				w.fault("harness", fmt.Sprintf("%s could not be surveyed: %s", c.ID, why))
			}
		})
		if taken || why == "pending" {
			asked = append(asked, c)
			ended[c] = taken
		}
	}
	for range 120 {
		if !slices.ContainsFunc(asked, func(c *Client) bool { return !ended[c] }) || w.stopped() {
			break
		}
		w.Run(time.Second, nil)
	}
	if w.stopped() {
		return nil
	}
	screens := map[string]map[string][]string{}
	for _, c := range asked {
		if !ended[c] {
			w.fault("stuck", fmt.Sprintf("%s: not everything of chat %d opens", c.ID, chat.Slot))
			continue
		}
		var s map[string][]string
		_ = json.Unmarshal(c.do(map[string]any{"op": "screen"}), &s)
		screens[c.ID] = s
		if b, err := json.MarshalIndent(s, "", " "); err == nil && w.Keep {
			_ = os.WriteFile(w.path(fmt.Sprintf("log/%s.screen%d.json", c.ID, chat.Slot)), b, 0o600)
		}
	}
	return screens
}

func (r *Runner) compareSurveys(chat *Chat, screens map[string]map[string][]string) []difference {
	w := r.W
	var out []difference
	for _, c := range w.Clients {
		fresh, own := screens[freshOf(c)], screens[c.ID]
		if c.ID == freshOf(c) || fresh == nil || own == nil || !r.versions.alike(w.Clients, c.ID, freshOf(c)) {
			continue
		}
		v := c.Look()
		held := v != nil && v.Open != nil && slices.ContainsFunc(v.Open.Pending, func(p Row) bool { // behind one that did not go out
			return p.State == "waiting" || p.State == "uncertain"
		})
		for _, region := range regionsOf(fresh, own) {
			if standsOpen(region) || private(fresh, region) || private(own, region) {
				continue
			}
			old := r.versions.lacked("meters")
			if old && slices.Contains(meters, region) || held && region == "transcript waiting" {
				continue
			}
			theirs, mine := shared(fresh[region], r.client(freshOf(c)), old), shared(own[region], c, old)
			if held { // whose own message comes first offers no Retry of the last turn
				theirs, mine = without("[disabled]", theirs), without("[disabled]", mine)
			}
			if r.versions.lacked("facts") || r.versions.lacked("seen") { // every device knows only what it showed itself
				theirs, mine = seen(theirs), seen(mine)
			}
			if region == "overview jobs" && slices.ContainsFunc(mine, func(l string) bool { return strings.Contains(l, "(Jobs counts unknown)") }) && !slices.Equal(theirs, mine) {
				w.known("an open Android phone does not learn the number of jobs again after another helper has started", fmt.Sprintf("%s, chat %d", c.ID, chat.Slot))
				counts := func(l string) bool { return jobCount.MatchString(l) }
				theirs, mine = slices.DeleteFunc(slices.Clone(theirs), counts), slices.DeleteFunc(slices.Clone(mine), counts)
			}
			if d := diff(theirs, mine); d != "" {
				for _, x := range []*Client{r.client(freshOf(c)), c} {
					w.K.Trace.Note(x.ID, "screen", fmt.Sprintf("%s: %.4000s", region, strings.Join(screens[x.ID][region], " / ")))
				}
				if region == "corrected" {
					d = fmt.Sprintf("%.500s", strings.Join(own[region], "; "))
				}
				out = append(out, difference{c.ID, region, d})
			}
		}
	}
	return out
}

// private reports whether a client says itself that a region depends on what
// only this device has.
func private(screen map[string][]string, region string) bool {
	lines, named := screen[region]
	return named && lines == nil
}

// contextUse is how much of the model's window was used last. An open client
// learns it with the status of the session (docs/product/session-activity.md),
// but a status without meters, from an older version, leaves it as it was.
var contextUse = regexp.MustCompile(`(Context: )[\d.]+K?( of [\d.]+K? tokens used, )\d+( percent)|\d+%( [\d.]+K?)( / [\d.]+K)`)

// meters are the pages that show those figures together with tokens and times.
var meters = []string{"overview about", "overview session info"}

func without(mark string, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.Replace(l, mark, "", 1)
	}
	return out
}

// seen takes the marks of unread sessions out of a list.
func seen(lines []string) []string {
	var out []string
	for _, l := range lines {
		if !strings.HasPrefix(strings.TrimSpace(l), "rail-row-unread-label") {
			out = append(out, strings.ReplaceAll(l, "[unread]", ""))
		}
	}
	return out
}

// shared is what a client's screen shows that others can know of. The old ones
// among them do not say how much of the model's window is used.
func shared(lines []string, c *Client, old bool) []string {
	lines = slices.Clone(lines)
	for i, l := range lines {
		if old {
			lines[i] = contextUse.ReplaceAllString(l, "${1}#${2}#${3}${5}")
		}
	}
	if failure := c.failedTurn(); failure != "" {
		lines = slices.DeleteFunc(lines, func(l string) bool { return l == "div "+failure })
	}
	return lines
}

// failedTurn is the warning that a web page shows about the conversation in
// front because its last turn failed.
func (c *Client) failedTurn() string {
	if v := c.Look(); c.Host.Kind == "web" && v != nil && v.Open != nil && v.Open.Status == "systemError" {
		return v.Open.Error
	}
	return ""
}

// jobCount matches the lines of a phone's Jobs page that say how many there are.
var jobCount = regexp.MustCompile(`^\S+ (Jobs · (\d+|…)|\(Jobs counts unknown\) .*|\((All|Running|Done), (\d+|…)\)|\(\d+ running, \d+ done\))$`)

func regionsOf(screens ...map[string][]string) []string {
	var out []string
	for _, s := range screens {
		for region := range s {
			if !slices.Contains(out, region) {
				out = append(out, region)
			}
		}
	}
	slices.SortFunc(out, strings.Compare)
	return out
}
