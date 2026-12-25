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
func (r *Runner) survey(chat *Chat, whole bool) {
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
	screens := map[string]map[string][]string{}
	for _, c := range asked {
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
		if c.ID == freshOf(c) || fresh == nil || own == nil {
			continue
		}
		for _, region := range regionsOf(fresh, own) {
			a, b := readable(fresh[region]), readable(own[region])
			if d := diff(a, b); d != "" {
				w.fault("disagree", fmt.Sprintf("%s, chat %d open: %q of a fresh client and of this one: %s", c.ID, chat.Slot, region, d))
			}
		}
	}
}

// contextUse is a reading that an open client takes only when it reads the
// whole session, so it lags behind.
var contextUse = regexp.MustCompile(`(Context: )[\d.]+K?( of [\d.]+K? tokens used, )\d+( percent)|\d+%( [\d.]+K?)( / [\d.]+K)`)

// ownRow begins the messages that a browser holds back or could not deliver.
// Nobody else knows of them, and they stand below everything that was said.
var ownRow = regexp.MustCompile(`^li\[kind=(blocked|canceled|control-failure|orphaned|recovery|refused|refused-stop)\]`)

// ownNotice is what a phone says of the last thing that its person tried in
// vain. That the outcome is not known is no such notice: it has to end.
var ownNotice = regexp.MustCompile(`^action-error:(not-sent|refused) `)

func readable(lines []string) []string {
	var out []string
	for _, l := range lines {
		if ownRow.MatchString(l) {
			break
		}
		if ownNotice.MatchString(l) {
			continue
		}
		out = append(out, contextUse.ReplaceAllString(l, "${1}#${2}#${3}${5}"))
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
