//go:build dst

package sim

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Record is a conversation as saved on disk.
type Record struct {
	Entries []Entry
	Torn    bool // the last line was cut short
}

// Entry is one saved line.
type Entry struct {
	Seq   int
	At    time.Time
	Kind  string
	Turn  string
	Text  string
	Calls []SavedCall
	Raw   string
	// Attention names the notice that the entry delivers, if it does.
	Attention string
	// Final marks an answer that ended its turn.
	Final bool
	// Broken is how a turn ended that did not complete.
	Broken string
	// Said names the call whose words the entry marks as given to the person.
	Said string
	// Answers names the questions that a person's message answers, once the
	// entry says which; otherwise it answers every one that is open.
	Answers []string
	Named   bool
	// Old marks what a copy has from its source.
	Old bool
}

// SavedCall is a tool call or its result inside an entry.
type SavedCall struct {
	ID     string
	Name   string
	Result bool
	Text   string
	To     string // whom a call sends something
	Says   string // and what
	Failed bool   // the result is an error
	State  string // what a tool that keeps a state had after the call
	Tasks  []int  // the saved tasks that a call changes
}

// ReadRecord parses a transcript file.
func ReadRecord(file string) (*Record, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	r := &Record{}
	lines := bytes.Split(b, []byte("\n"))
	for i, line := range lines {
		if len(line) == 0 {
			continue
		}
		x, ok := parseEntry(line)
		if !ok {
			if i == len(lines)-1 {
				r.Torn = true
				continue
			}
			return r, fmt.Errorf("line %d of %s is damaged: %.200q", i+1, file, line)
		}
		if x.Kind != "" {
			r.Entries = append(r.Entries, x)
		}
	}
	return r, nil
}

// parseEntry reads one line. A line that is not an entry has no Kind, nor has
// a copy: when older history is folded into a summary, what is kept is written
// again behind the summary, with the number of the entry it repeats.
func parseEntry(line []byte) (Entry, bool) {
	var e struct {
		Kind string `json:"kind"`
		Seq  int    `json:"seq"`
		Turn struct {
			Kind       string    `json:"kind"`
			TurnID     string    `json:"turn_id"`
			At         time.Time `json:"timestamp"`
			CopyOf     int       `json:"original_ordinal"`
			Attention  string    `json:"attention_id"`
			Completion struct {
				Status string `json:"status"`
			} `json:"completion"`
			Asked *struct {
				Calls []struct {
					ID string `json:"callId"`
				} `json:"calls"`
			} `json:"ask_resolution"`
			Communicate struct {
				EndTurn bool   `json:"end_turn"`
				CallID  string `json:"call_id"`
			} `json:"communicate"`
			Message struct {
				Content []struct {
					Kind       string     `json:"kind"`
					Text       string     `json:"text"`
					ToolCall   *savedTool `json:"tool_call"`
					ToolResult *struct {
						ID      string          `json:"tool_call_id"`
						Content json.RawMessage `json:"content"`
						State   json.RawMessage `json:"tool_state"`
						Failed  bool            `json:"is_error"`
					} `json:"tool_result"`
				} `json:"content"`
			} `json:"message"`
		} `json:"turn"`
	}
	if json.Unmarshal(line, &e) != nil {
		return Entry{}, false
	}
	if e.Kind != "entry" || e.Turn.CopyOf != 0 {
		return Entry{}, true
	}
	x := Entry{Seq: e.Seq, At: e.Turn.At, Kind: e.Turn.Kind, Turn: e.Turn.TurnID, Raw: string(line), Attention: e.Turn.Attention, Final: e.Turn.Communicate.EndTurn, Said: e.Turn.Communicate.CallID}
	if s := e.Turn.Completion.Status; s != "completed" {
		x.Broken = s
	}
	if e.Turn.Asked != nil {
		x.Named = true
		for _, c := range e.Turn.Asked.Calls {
			x.Answers = append(x.Answers, c.ID)
		}
	}
	var text []string
	for _, c := range e.Turn.Message.Content {
		if c.Text != "" {
			text = append(text, c.Text)
		}
		if c.ToolCall != nil {
			x.Calls = append(x.Calls, SavedCall{ID: c.ToolCall.ID, Name: c.ToolCall.Name, To: c.ToolCall.Arguments.To, Says: c.ToolCall.Arguments.Content, Tasks: changedTasks(c.ToolCall)})
			if c.ToolCall.Name == "communicate" && c.ToolCall.Arguments.Next != "log_quietly_and_end_turn" { // this is how a model speaks to the user
				text = append(text, cmp.Or(c.ToolCall.Arguments.Content, c.ToolCall.Arguments.Message))
			}
		}
		if c.ToolResult != nil {
			x.Calls = append(x.Calls, SavedCall{ID: c.ToolResult.ID, Result: true, Text: string(c.ToolResult.Content), State: string(c.ToolResult.State), Failed: c.ToolResult.Failed})
		}
	}
	x.Text = strings.Join(text, "\n")
	return x, true
}

type savedTool struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments struct {
		Content string `json:"content"`
		Message string `json:"message"` // its name in older versions
		Next    string `json:"next"`
		To      string `json:"to"`

		Update json.RawMessage `json:"update"`
	} `json:"arguments"`
}

func changedTasks(c *savedTool) []int {
	var tasks []struct {
		ID int `json:"id"`
	}
	if c.Name != "task_list" || json.Unmarshal(c.Arguments.Update, &tasks) != nil {
		return nil
	}
	var ids []int
	for _, t := range tasks {
		ids = append(ids, t.ID)
	}
	return ids
}
