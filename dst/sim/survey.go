//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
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
// A page may show what it still waits for with no more than a mark in its text,
// so whoever finds a difference looks once more: a real one is there to stay.
func (r *Runner) survey(chat *Chat, whole bool) {
	first := r.surveyed(chat, whole)
	if len(first) == 0 {
		return
	}
	r.W.Run(10*time.Second, nil)
	for _, d := range r.surveyed(chat, whole) {
		if slices.ContainsFunc(first, func(x difference) bool { return x.client == d.client && x.region == d.region }) {
			r.W.fault("disagree", fmt.Sprintf("%s, chat %d open: %q of a fresh client and of this one: %s", d.client, chat.Slot, d.region, d.what))
		}
	}
}

type difference struct{ client, region, what string }

func (r *Runner) surveyed(chat *Chat, whole bool) []difference {
	w := r.W
	var out []difference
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
	screens := map[string]map[string][]string{}
	held := map[string]bool{} // clients whose messages wait for one that did not go out
	for _, c := range asked {
		if v := c.Look(); v != nil && v.Open != nil {
			held[c.ID] = slices.ContainsFunc(v.Open.Pending, func(p Row) bool { return p.State == "waiting" || p.State == "uncertain" })
		}
		if !ended[c] {
			w.fault("stuck", fmt.Sprintf("%s: not everything of chat %d opens", c.ID, chat.Slot))
			continue
		}
		var s map[string][]string
		_ = json.Unmarshal(c.do(map[string]any{"op": "screen"}), &s)
		screens[c.ID] = s
	}
	for _, c := range asked {
		fresh, own := screens[freshOf(c)], screens[c.ID]
		if c.ID == freshOf(c) || fresh == nil || own == nil || !r.versions.alike(w.Clients, c.ID, freshOf(c)) {
			continue
		}
		for _, region := range regionsOf(fresh, own) {
			old := r.versions.lacked("meters")
			if old && slices.Contains(meters, region) || held[c.ID] && slices.Contains(sending, region) {
				continue
			}
			a, b := readable(fresh[region], old), readable(own[region], old)
			if held[c.ID] { // whose own message comes first offers no Retry of the last turn
				a, b = without("[disabled]", a), without("[disabled]", b)
			}
			if r.versions.lacked("facts") || r.versions.lacked("seen") {
				a, b = unmarked(a), unmarked(b)
			}
			if d := diff(a, b); d != "" {
				out = append(out, difference{c.ID, region, d})
			}
		}
	}
	return out
}

// contextUse is how much of the model's window was used last. An open client
// learns it with the status of the session (docs/product/session-activity.md),
// but a status without meters, from an older version, leaves it as it was.
var contextUse = regexp.MustCompile(`(Context: )[\d.]+K?( of [\d.]+K? tokens used, )\d+( percent)|\d+%( [\d.]+K?)( / [\d.]+K)`)

// ownRow begins the messages that a browser holds back or could not deliver.
// Nobody else knows of them, and they stand below everything that was said.
var ownRow = regexp.MustCompile(`^li\[kind=(blocked|canceled|control-failure|orphaned|recovery|refused|refused-stop|waiting)\]`)

// meters are the pages that show those figures together with tokens and times.
var meters = []string{"overview about", "overview session info"}

// sending are the pages of the phone that say how the next message will go out.
var sending = []string{"session", "transcript waiting"}

func without(mark string, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.Replace(l, mark, "", 1)
	}
	return out
}

// unmarked leaves out what is unread. Without the end of the last turn from the
// hub, each browser alone knows what it has not shown yet.
func unmarked(lines []string) []string {
	var out []string
	for _, l := range lines {
		if !strings.HasPrefix(strings.TrimSpace(l), "rail-row-unread-label") {
			out = append(out, strings.Replace(l, "[unread]", "", 1))
		}
	}
	return out
}

func readable(lines []string, old bool) []string {
	var out []string
	for _, l := range lines {
		if ownRow.MatchString(l) {
			break
		}
		if old {
			l = contextUse.ReplaceAllString(l, "${1}#${2}#${3}${5}")
		}
		out = append(out, l)
	}
	return out
}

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
