package schema

import (
	"os"
	"path/filepath"
	"runtime"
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

// CanonicalStateDir anchors a relative --state-dir to the process working
// directory at session construction and resolves it to its physical path: a
// state dir reached through a symlink keeps that component in an Abs-only
// resolution, and the sandbox's file tools refuse symlinked ancestors on some
// hosts (macOS's /tmp, /var), which would turn a path the session records —
// attachment paths named to the model, transcript locations — into a
// deterministic refusal for a later reader whose working directory differs.
// Empty means "no state directory" and stays empty. A path that does not
// resolve — most commonly a state dir that has not been created yet —
// resolves its deepest existing ancestor instead, with the missing tail
// joined back unchanged, so a fresh state dir behind a symlinked parent
// records the physical path it will occupy rather than the symlinked form.
func CanonicalStateDir(dir string) string {
	if dir == "" {
		return dir
	}
	// Anchor relative paths BEFORE resolving anything —
	// anchorRelativeStateDir carries the platform-aware anchoring
	// rationale — then walk the components top-down, resolving
	// symlinks as they accumulate so ".." pops the resolved parent. The
	// walk ends at the first component that does not exist, joining the
	// missing tail back unchanged, and always terminates: the root
	// resolves.
	if filepath.IsAbs(dir) {
		return resolveStatePathComponents(dir)
	}
	anchored, ok := anchorRelativeStateDir(dir)
	if !ok {
		// No faithful anchor is available; the cleaning Abs is the
		// best remaining answer.
		abs, aerr := filepath.Abs(dir)
		if aerr != nil {
			return dir
		}
		return resolveStatePathComponents(abs)
	}
	return resolveStatePathComponents(anchored)
}

// anchorRelativeStateDir anchors a relative --state-dir for the
// component walk. The platform split is a runtime check, not
// per-platform files: every caller anchors a state dir the same way on
// every GOOS.
//
// Windows routes only its volume-bearing input classes through
// filepath.Abs, which delegates to syscall.FullPath (GetFullPathName):
// drive-relative (C:state) belongs to the current directory of its own
// drive and volume-root (\state) to the current drive's root, so
// concatenating the process cwd corrupts C:state into D:\cwd\C:state.
// GetFullPathName folds ".." lexically, an unavoidable trade for those
// classes, whose per-drive anchoring nothing else provides. Plain
// relative Windows inputs must NOT go through it: they fall through to
// the raw cwd anchoring below, which keeps ".." raw for the component
// walk to pop against a symlink or junction's physical parent.
//
// Every other input anchors through the RAW process cwd without
// cleaning: anchoring through filepath.Abs can preserve a lexical
// symlinked working directory, because os.Getwd prefers PWD whenever
// it matches ".", so a shell that cd'd through a symlink hands us the
// lexical form — the walk physicalizes it either way. Abs would also
// Clean ".." lexically, which is wrong across a symlink: the kernel
// resolves `link/../state` against the physical parent of link's
// target, while Clean folds it to link's lexical parent. Concatenation
// keeps every component raw so the walk can pop ".." against the
// resolved parent. On Getwd failure no faithful anchor is available;
// the caller falls back to the cleaning Abs.
func anchorRelativeStateDir(dir string) (string, bool) {
	if runtime.GOOS == "windows" && (filepath.VolumeName(dir) != "" || (len(dir) > 0 && os.IsPathSeparator(dir[0]))) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return dir, false
		}
		return abs, true
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	return cwd + string(filepath.Separator) + dir, true
}

// resolveStatePathComponents walks an absolute path component by component,
// resolving each existing component's symlinks before the next is applied,
// so ".." pops the physical parent the kernel would choose. The first
// component that does not exist ends the walk with the remaining tail joined
// back unchanged; a component that exists but will not resolve (e.g. a
// permission failure mid-walk) stays lexical and the walk continues.
func resolveStatePathComponents(abs string) string {
	sep := string(filepath.Separator)
	vol := filepath.VolumeName(abs)
	root := filepath.Join(vol, sep)
	rest := strings.TrimPrefix(strings.TrimPrefix(abs, vol), sep)
	if rest == "" {
		return root
	}
	resolved := root
	parts := strings.Split(rest, sep)
	for i, comp := range parts {
		switch comp {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		candidate := filepath.Join(resolved, comp)
		if target, lerr := filepath.EvalSymlinks(candidate); lerr == nil {
			resolved = target
			continue
		}
		if _, serr := os.Lstat(candidate); serr != nil {
			return filepath.Join(append([]string{resolved}, parts[i:]...)...)
		}
		resolved = candidate
	}
	return resolved
}
