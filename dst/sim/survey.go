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
// its end only to the clients that look later, so all of them look again.
func (r *Runner) survey(chat *Chat, whole bool) {
	alive := r.alive()
	screens := r.surveyOnce(chat, whole)
	if r.alive() != alive && !r.W.stopped() {
		r.W.Run(5*time.Second, nil)
		screens = r.surveyOnce(chat, whole)
	}
	r.compareSurveys(chat, screens)
}

// alive counts the sessions with a running daemon.
func (r *Runner) alive() int {
	n := 0
	for _, c := range r.chats() {
		if c.Daemon != nil && !c.Daemon.Exited {
			n++
		}
	}
	return n
}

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

func (r *Runner) compareSurveys(chat *Chat, screens map[string]map[string][]string) {
	w := r.W
	for _, c := range w.Clients {
		fresh, own := screens[freshOf(c)], screens[c.ID]
		if c.ID == freshOf(c) || fresh == nil || own == nil {
			continue
		}
		for _, region := range regionsOf(fresh, own) {
			if strings.HasPrefix(region, "page ") { // stood open here only; "corrected" compares it with the same page opened anew
				continue
			}
			if unknown(fresh, region) || unknown(own, region) {
				continue
			}
			a, b := readable(fresh[region]), readable(own[region])
			if v := c.Look(); v != nil && !r.keepsSeen(v.Sessions) {
				a, b = seen(a), seen(b)
			}
			if d := diff(a, b); d != "" {
				w.fault("disagree", fmt.Sprintf("%s, chat %d open: %q of a fresh client and of this one: %s", c.ID, chat.Slot, region, d))
			}
		}
	}
}

// unknown reports whether a client says itself that a region depends on what
// only this device has.
func unknown(screen map[string][]string, region string) bool {
	lines, named := screen[region]
	return named && lines == nil
}

// contextUse is a reading that an open client takes only when it reads the
// whole session, so it lags behind.
var contextUse = regexp.MustCompile(`^(meter \(Context: |div \d+% [\d.]+K? / |session-details-context ).*`)

// noteSaved is the line under the shared note. It tells the device that saved
// the note so, and every other one what saving would do.
var noteSaved = regexp.MustCompile(`^(note-status:(saved|wakesAgent)\b.*|(was |now )?div (Saved|Saving will wake the agent\.))$`)

func readable(lines []string) []string {
	var out []string
	for _, l := range lines {
		if noteSaved.MatchString(l) {
			continue
		}
		out = append(out, contextUse.ReplaceAllStringFunc(l, func(l string) string { return strings.Map(noDigit, l) }))
	}
	return out
}

func noDigit(c rune) rune {
	if c >= '0' && c <= '9' || c == '.' || c == 'K' {
		return -1
	}
	return c
}

// unreadLine is what only an unread session has, and in "corrected" the title
// that lost the mark.
var unreadLine = regexp.MustCompile(`^((was |now )?rail-row-unread-label|(was |now )rail-row-title)`)

// seen takes the marks of unread sessions out of a list.
func seen(lines []string) []string {
	var out []string
	for _, l := range lines {
		if !unreadLine.MatchString(l) {
			out = append(out, strings.ReplaceAll(l, "[unread]", ""))
		}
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
