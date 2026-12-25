package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/llm"
)

// LoadOrRebuildTasks loads the task list a session owns into store. A damaged
// list is first replaced by the newest one that a conversation working on it
// recorded, with the damaged file kept beside it. A list no conversation
// recorded is unknown: it stays unavailable, and its file as it is.
func LoadOrRebuildTasks(store *task.TaskStore, stateDir, sessionID string) error {
	err := store.Load()
	if !errors.Is(err, task.ErrTaskListDamaged) {
		return err
	}
	recorded, rebuildErr := newestRecordedTasks(context.Background(), stateDir, sessionID)
	if rebuildErr == nil {
		// Every process replaces a damaged list under the session's lock, and a
		// daemon saves its list only after it could load one, so no rebuild
		// undoes a later save.
		rebuildErr = schema.WithSessionMetaWriteLock(stateDir, sessionID, func() error {
			return store.ReplaceDamaged(recorded)
		})
	}
	if rebuildErr != nil {
		return errors.Join(err, fmt.Errorf("rebuild task list of %s: %w", sessionID, rebuildErr))
	}
	componentlog.New("agent").Warn("damaged task list rebuilt from the session's records", "session", sessionID, "state_dir", stateDir)
	return nil
}

// recordedTasks is a task list as a conversation recorded it.
type recordedTasks struct {
	tasks []task.Task
	// changed is the time of the last change the list shows. Every change of a
	// list stamps a task, whichever conversation made it.
	changed time.Time
}

func (r *recordedTasks) offer(tasks []task.Task) {
	var changed time.Time
	for _, t := range tasks {
		for _, at := range []*time.Time{t.CreatedAt, t.UpdatedAt, t.CompletedAt} {
			if at != nil && at.After(changed) {
				changed = *at
			}
		}
	}
	if len(tasks) > 0 && !changed.Before(r.changed) {
		r.tasks, r.changed = tasks, changed
	}
}

// newestRecordedTasks returns the newest state of the task list that sessionID
// owns: what it started with, and what every task_list result in its transcript
// and in those of the delegates that share the list showed.
func newestRecordedTasks(ctx context.Context, stateDir, sessionID string) ([]task.Task, error) {
	header, err := readTranscriptHeader(ctx, stateDir, sessionID)
	if err != nil {
		return nil, err
	}
	rootID := sessionID
	delegate := false
	if header.ParentSessionID != "" {
		ancestorID, descriptor, err := findDelegateDescriptor(ctx, stateDir, header)
		if err != nil {
			return nil, err
		}
		if descriptor != nil {
			rootID, delegate = ancestorID, true
		}
	}
	var newest recordedTasks
	if header.ParentSessionID == "" || delegate {
		// A fork's header repeats the list its parent started with.
		newest.offer(header.AgentTasks)
	}
	state, journal, _, err := scanRootDelegateState(ctx, stateDir, rootID)
	if err != nil {
		return nil, err
	}
	if journal.unreadable {
		return nil, fmt.Errorf("delegate journal of %s is unreadable", rootID)
	}
	conversations := []string{sessionID}
	for _, aggregate := range state {
		if aggregate != nil && aggregate.Descriptor.SharedTaskStoreOwnerSessionID == sessionID {
			conversations = append(conversations, aggregate.Descriptor.ChildSessionID)
		}
	}
	for _, id := range conversations {
		err := scanOwnTurns(ctx, stateDir, id, func(turn schema.Turn) {
			for _, part := range turn.Message.Content {
				if part.Kind != llm.ContentToolResult || part.ToolResult == nil || part.ToolResult.IsError || part.ToolResult.Name != "task_list" {
					continue
				}
				var tasks []task.Task
				if json.Unmarshal(part.ToolResult.ToolState, &tasks) == nil {
					newest.offer(tasks)
				}
			}
		})
		if err != nil && (id == sessionID || !errors.Is(err, os.ErrNotExist)) {
			return nil, err
		}
	}
	if newest.tasks == nil {
		return nil, errors.New("no conversation recorded the list")
	}
	return newest.tasks, nil
}

// scanOwnTurns visits every turn a session recorded itself, leaving out those a
// fork copied from its parent and those a compaction copied from its own.
func scanOwnTurns(ctx context.Context, stateDir, sessionID string, visit func(schema.Turn)) error {
	return scanRecordedTurns(ctx, stateDir, sessionID, func(turn schema.Turn) {
		if turn.OriginalOrdinal == nil && (turn.Authorship == nil || !turn.Authorship.Inherited) {
			visit(turn)
		}
	})
}

// findDelegateDescriptor looks for the session in the delegate journal of each
// of its ancestors, nearest first: the one that holds it belongs to the root of
// its tree. A nil descriptor means the session is no delegate.
func findDelegateDescriptor(ctx context.Context, stateDir string, header transcript.Header) (string, *delegatestore.Descriptor, error) {
	seen := map[string]bool{header.SessionID: true}
	for ancestorID := header.ParentSessionID; ancestorID != "" && !seen[ancestorID]; {
		if err := schema.ValidateSessionID(ancestorID); err != nil {
			return "", nil, err
		}
		seen[ancestorID] = true
		state, journal, _, err := scanRootDelegateState(ctx, stateDir, ancestorID)
		if err != nil {
			return "", nil, err
		}
		if journal.unreadable {
			return "", nil, fmt.Errorf("delegate journal of %s is unreadable", ancestorID)
		}
		for _, aggregate := range state {
			if aggregate != nil && aggregate.Descriptor.ChildSessionID == header.SessionID {
				return ancestorID, &aggregate.Descriptor, nil
			}
		}
		ancestor, err := readTranscriptHeader(ctx, stateDir, ancestorID)
		if errors.Is(err, os.ErrNotExist) && header.Depth == 0 {
			// Only a delegate, or a fork of one, records a depth. Any other
			// session's ancestors are its sources, which their owner may delete.
			break
		}
		if err != nil {
			return "", nil, err
		}
		ancestorID = ancestor.ParentSessionID
	}
	return "", nil, nil
}

func readTranscriptHeader(ctx context.Context, stateDir, sessionID string) (transcript.Header, error) {
	file, err := openTranscriptFile(schema.SessionTranscriptPath(stateDir, sessionID), stateDir)
	if err != nil {
		return transcript.Header{}, fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = file.Close() }()
	header, err := transcript.ReadHeader(ctx, bufio.NewReader(file), transcript.DefaultMaxLineBytes)
	if err != nil {
		return transcript.Header{}, fmt.Errorf("read transcript header: %w", err)
	}
	if header.SessionID != sessionID {
		return transcript.Header{}, fmt.Errorf("transcript of %s names session %s", sessionID, header.SessionID)
	}
	return header, nil
}

// scanRecordedTurns visits every turn of a session's transcript. A transcript
// with a corrupt line still describes the session up to that line: opening the
// session then reports the transcript, which is what is wrong with it.
func scanRecordedTurns(ctx context.Context, stateDir, sessionID string, visit func(schema.Turn)) error {
	file, err := openTranscriptFile(schema.SessionTranscriptPath(stateDir, sessionID), stateDir)
	if err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = file.Close() }()
	_, err = transcript.Scan(ctx, file, transcript.DefaultMaxLineBytes, func(_ []byte, entry transcript.Entry) error {
		visit(entry.Turn)
		return nil
	})
	var line *transcript.LineError
	var read *fs.PathError
	if errors.As(err, &line) && !errors.As(err, &read) {
		return nil
	}
	return err
}
