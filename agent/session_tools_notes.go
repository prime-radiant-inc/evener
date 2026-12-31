package agent

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/notes"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
)

// registerNotesTools registers the shared-notes agent tools into reg,
// mirroring registerGoalTools: notes_agent_set, urls_add, urls_remove,
// notes_read. There is deliberately no notes_human_set tool — the human
// whiteboard is owned by the hub channel (ownership by channel absence).
//
// Each mutating tool runs its mutation, persistence, and announcement as one
// serialized unit through the notesGuard mutate* helpers (notesUpdateMu from
// store through emission), so concurrent mutations publish in store order and
// a stale event never wins at the projector (G1).
func registerNotesTools(reg *tool.Registry, deps *toolDeps) error {
	if err := deps.register(reg, tool.RegisteredTool{
		Definition: tool.DefNotesAgentSet(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			note, _ := args["content"].(string)
			stored, _, _, _, err := deps.notesGuard.mutateAgentNote(note)
			if err != nil {
				return nil, err
			}
			return tool.StateResult{
				Output: "Agent note recorded.",
				State:  map[string]any{"agentNote": stored},
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := deps.register(reg, tool.RegisteredTool{
		Definition: tool.DefUrlsAdd(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			rawURL, _ := args["url"].(string)
			label, _ := args["label"].(string)
			entry, _, err := deps.notesGuard.mutateAddURL(rawURL, label)
			if err != nil {
				return nil, err
			}
			output := replay.NotesURLAddedPrefix + notes.FormatLinkLine(entry)
			if !urlsAddTargetAccessible(env, entry.URL) {
				output += "\n" + urlsAddLocalUnavailableNote
			}
			return tool.StateResult{
				// The model never sees the State side-channel (only Output
				// reaches it), yet urls_remove requires the entry id — so the
				// id rides the human-readable output beside the URL/label.
				Output: output,
				State:  entry,
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := deps.register(reg, tool.RegisteredTool{
		Definition: tool.DefUrlsRemove(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			id, _ := args["id"].(string)
			removed, _, err := deps.notesGuard.mutateRemoveURL(id)
			if err != nil {
				return nil, err
			}
			if !removed {
				return nil, fmt.Errorf("urls/remove: no URL entry with id %q", id)
			}
			return tool.StateResult{
				Output: "URL removed.",
				State:  map[string]any{"id": id},
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := deps.register(reg, tool.RegisteredTool{
		Definition: tool.DefNotesRead(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			_ = args
			human, agent, urls := deps.notesGuard.SnapshotAll()
			lines := []string{}
			if human != "" {
				lines = append(lines, notes.FormatField("Human:", human))
			}
			if agent != "" {
				lines = append(lines, notes.FormatField("Agent:", agent))
			}
			for _, u := range urls {
				lines = append(lines, notes.FormatLinkLine(u))
			}
			out := strings.Join(lines, "\n")
			if out == "" {
				out = "No shared notes."
			}
			return tool.StateResult{
				Output: out,
				State: map[string]any{
					"humanNote": human,
					"agentNote": agent,
					"urls":      urls,
				},
			}, nil
		},
	}); err != nil {
		return err
	}
	return nil
}

// urlsAddLocalUnavailableNote follows a saved local file link whose target the
// session execution environment cannot reach now. It is transient tool-result
// feedback, not part of the stored entry.
const urlsAddLocalUnavailableNote = "The link is saved, but its local target is not reachable from this session right now."

// urlsAddTargetAccessible reports whether storedURL names a local file target
// the session execution environment can reach right now. Remote links are
// left unprobed. The stored URL was already canonicalized and scoped to the
// session's served roots, and env.FileExists applies the environment's own
// permission boundary, so a masked or out-of-policy target reports unavailable
// without revealing whether it exists. It does not test file readability or
// network reachability.
func urlsAddTargetAccessible(env execenv.ExecutionEnvironment, storedURL string) bool {
	if env == nil {
		return true
	}
	parsed, err := url.Parse(storedURL)
	if err != nil || parsed.Scheme != "file" || parsed.Path == "" {
		return true
	}
	return env.FileExists(parsed.Path)
}

// notesUpdatedData converts a notes snapshot into the public event payload
// shared by every notes mutation boundary.
func notesUpdatedData(human, agent string) events.NotesUpdatedData {
	return events.NotesUpdatedData{HumanNote: human, AgentNote: agent}
}

// urlsUpdatedData converts a URL list snapshot into the public event payload
// shared by every URL-list mutation boundary.
func urlsUpdatedData(urls []schema.SessionURL) events.UrlsUpdatedData {
	entries := make([]events.SessionURLData, 0, len(urls))
	for _, u := range urls {
		entries = append(entries, events.SessionURLData{
			ID:      u.ID,
			URL:     u.URL,
			Label:   u.Label,
			AddedBy: u.AddedBy,
			AddedAt: u.AddedAt,
		})
	}
	if entries == nil {
		entries = []events.SessionURLData{}
	}
	return events.UrlsUpdatedData{URLs: entries}
}
