package schema

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// SessionsSubdir is the directory, under a state directory, where every
// session's flat files live: the transcript and event-log JSONL, the API log,
// and the meta.json snapshot with its lock.
const SessionsSubdir = "sessions"

const (
	// SessionTranscriptSuffix names a session's transcript JSONL.
	SessionTranscriptSuffix = ".transcript.jsonl"
	// SessionAttentionCheckpointSuffix follows a transcript's name in the
	// checkpoint of its delegate attention, which is derived from it.
	SessionAttentionCheckpointSuffix = ".attention"
	// SessionMetaSuffix names a session's meta.json snapshot.
	SessionMetaSuffix = ".meta.json"
	// SessionMetaLockSuffix names the cross-process lock beside the meta.json.
	SessionMetaLockSuffix = SessionMetaSuffix + ".lock"
	// SessionMetaDamagedSuffix names a damaged meta.json kept beside the one
	// that replaced it; further distinct ones carry a number after it.
	SessionMetaDamagedSuffix = SessionMetaSuffix + damagedFileSuffix
	// SessionAPILogSuffix names a session's provider API log.
	SessionAPILogSuffix = ".api.jsonl"
	// SessionLogSuffix names a session's event log.
	SessionLogSuffix = ".log.jsonl"
)

// sessionDelegateJournalName names the per-session delegates journal, the
// lifecycle authority every reader of a session's delegate subtree folds.
const sessionDelegateJournalName = "delegates.jsonl"

// SessionArtifactSuffixes lists every flat file a session owns that goes away
// with it. The tombstone (SessionMetaTombstoneSuffix) is excluded: it must
// outlive the removal. A transcript goes before the checkpoint derived from it,
// so a reader that writes a checkpoint in between finds the transcript gone.
var SessionArtifactSuffixes = []string{
	SessionMetaSuffix,
	SessionMetaLockSuffix,
	SessionMetaDamagedSuffix,
	SessionTranscriptSuffix,
	SessionTranscriptSuffix + SessionAttentionCheckpointSuffix,
	SessionAPILogSuffix,
	SessionLogSuffix,
	SessionLivelockSuffix,
}

// SessionsDir returns <stateDir>/sessions.
func SessionsDir(stateDir string) string {
	return filepath.Join(stateDir, SessionsSubdir)
}

// SessionTranscriptPath returns the session's transcript JSONL path.
func SessionTranscriptPath(stateDir, sessionID string) string {
	return filepath.Join(SessionsDir(stateDir), sessionID+SessionTranscriptSuffix)
}

// SessionMetaPath returns the session's meta.json path.
func SessionMetaPath(stateDir, sessionID string) string {
	return filepath.Join(SessionsDir(stateDir), sessionID+SessionMetaSuffix)
}

// SessionAPILogPath returns the session's API log path.
func SessionAPILogPath(stateDir, sessionID string) string {
	return filepath.Join(SessionsDir(stateDir), sessionID+SessionAPILogSuffix)
}

// SessionLogPath returns the session's event log path.
func SessionLogPath(stateDir, sessionID string) string {
	return filepath.Join(SessionsDir(stateDir), sessionID+SessionLogSuffix)
}

// SessionDelegateJournalPath returns the session's delegates journal path:
// <stateDir>/sessions/<sessionID>/delegates.jsonl.
func SessionDelegateJournalPath(stateDir, sessionID string) string {
	return filepath.Join(SessionWorkDir(stateDir, sessionID), sessionDelegateJournalName)
}

// SessionWorkDir returns the session's own directory under sessions/, where its
// jobs, delegates journal, and worktrees live: <stateDir>/sessions/<sessionID>.
// An unpersisted session (no durable state directory) keeps that directory under
// unpersistedStateRoot instead, so its files never resolve against the process
// working directory or a directory another account can reach.
func SessionWorkDir(stateDir, sessionID string) string {
	return filepath.Join(SessionsDir(SessionStateRoot(stateDir)), sessionID)
}

// SessionStateRoot is the directory a session's work dir lives under: its
// durable state directory, or unpersistedStateRoot when it has none. When that
// root cannot be created the result is a path beneath os.DevNull, under which
// nothing can be created or found.
func SessionStateRoot(stateDir string) string {
	if strings.TrimSpace(stateDir) != "" {
		return stateDir
	}
	root, err := unpersistedStateRoot()
	if err != nil {
		return filepath.Join(os.DevNull, "evener-unpersisted")
	}
	return root
}

// unpersistedStateRoot is this process's stand-in state root for sessions
// without a durable state directory. os.MkdirTemp gives it an unpredictable
// name and mode 0700, so no other account can read those sessions' job
// journals or pre-create their directories. Every unpersisted session in the
// process shares it, and each session removes its own work dir when it closes.
var unpersistedStateRoot = sync.OnceValues(func() (string, error) {
	return os.MkdirTemp("", "evener-unpersisted-")
})
