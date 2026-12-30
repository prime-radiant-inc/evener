package jobview

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// ErrNotFound identifies a missing job independently of the recovery message.
var ErrNotFound = errors.New("job not found")

// NotFound is the shared not-found error for a job lookup by id. It points
// the model at job_list to recover: an unknown id is usually a guessed value or a
// foreground command whose output rode inline and kept no durable job — in both
// cases job_list shows the ids that actually exist.
func NotFound(jobID string) error {
	return &jobNotFoundError{jobID: jobID}
}

type jobNotFoundError struct{ jobID string }

func (e *jobNotFoundError) Error() string {
	return fmt.Sprintf("job %q not found — use job_list to see this session's jobs", e.jobID)
}

func (e *jobNotFoundError) Unwrap() error { return ErrNotFound }

const localJobProjectLookupLimit = 256

type localJobLocation struct {
	StateDir       string
	OwnerSessionID string
	Record         *jobstore.JobRecord
}

// ValidateLocalJobJournal rejects journals reached through an unsafe layout,
// symlink, or non-regular leaf before a caller lets jobstore open the path.
// The returned bool is false for an invalid prefix or missing journal, which
// callers treat as not found. The Lstat-to-open residual TOCTOU window remains.
func ValidateLocalJobJournal(stateDir, path string) (os.FileInfo, bool, error) {
	if transcriptsearch.ValidateLayoutPrefix(stateDir) != nil {
		return nil, false, nil //nolint:nilerr // symlinked prefix is skip-worthy, not an error
	}
	if err := filecheck.SymlinkErrorDeep(path, schema.SessionStateRoot(stateDir)); err != nil {
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
			return nil, false, nil //nolint:nilerr // journal gone through the symlink → not found
		}
		return nil, false, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil //nolint:nilerr // journal gone → not found (skip-worthy)
		}
		return nil, false, fmt.Errorf("stat journal: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("journal is not a regular file")
	}
	return info, true, nil
}

type localJobProjectDirectory interface {
	ReadDir(n int) ([]fs.DirEntry, error)
	Close() error
}

var openLocalJobProjectDirectory = func(path string) (localJobProjectDirectory, error) {
	return os.Open(path)
}

func locateLocalJob(currentStateDir, jobID string) (localJobLocation, error) {
	ownerSessionID, err := identifier.JobOwnerSessionID(jobID)
	if err != nil {
		return localJobLocation{}, fmt.Errorf("invalid job identifier %q: %w", jobID, err)
	}
	current, found, err := findLocalJobInProject(currentStateDir, ownerSessionID, jobID)
	if err != nil {
		return localJobLocation{}, err
	}
	if found {
		return current, nil
	}

	stateHome := userdirs.StateHomeForBucketDir(currentStateDir)
	if stateHome == "" {
		return localJobLocation{}, NotFound(jobID)
	}
	// Validate the layout prefix before opening the projects directory:
	// os.Open follows symlinks, so a symlinked evener/ ancestor would let
	// the sibling sweep read entries from outside the state root.
	if err := transcriptsearch.ValidateLayoutPrefix(currentStateDir); err != nil {
		return localJobLocation{}, fmt.Errorf("local job %q: %w", jobID, err)
	}
	projectsPath := filepath.Join(stateHome, "evener", "projects")
	dir, err := openLocalJobProjectDirectory(projectsPath)
	if err != nil {
		return localJobLocation{}, fmt.Errorf("open local projects for job %q: %w", jobID, err)
	}
	defer func() { _ = dir.Close() }()

	var match localJobLocation
	haveMatch := false
	var retainedErr error // first genuine sibling error (corruption/unreadability)
	entriesRead := 0
	for entriesRead < localJobProjectLookupLimit {
		entries, readErr := dir.ReadDir(localJobProjectLookupLimit - entriesRead)
		if len(entries) > localJobProjectLookupLimit-entriesRead {
			return localJobLocation{}, fmt.Errorf("enumerate local projects for job %q: directory reader exceeded requested bound", jobID)
		}
		entriesRead += len(entries)
		for _, entry := range entries {
			if entry.Name() == filepath.Base(currentStateDir) {
				continue
			}
			// Legacy and foreign-named project directories can contain jobs.
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			stateDir := filepath.Join(projectsPath, entry.Name())
			candidate, found, err := findLocalJobInProject(stateDir, ownerSessionID, jobID)
			if err != nil {
				// jobstore.ReadEvents returns nil for a missing file, so a
				// non-nil error is genuine corruption or unreadability — not
				// "not the target". Retain the first such error; if the
				// lookup would finish not-found, surface it instead of masking
				// corruption as "job not found". When the target IS found
				// elsewhere, the error is discarded (stray-dir tolerance).
				if retainedErr == nil {
					retainedErr = err
				}
				continue
			}
			if !found {
				continue
			}
			if haveMatch {
				return localJobLocation{}, fmt.Errorf("job %q is ambiguous across local projects", jobID)
			}
			match = candidate
			haveMatch = true
		}
		if errors.Is(readErr, io.EOF) {
			return finishLocalJobLookup(match, haveMatch, retainedErr, jobID)
		}
		if readErr != nil {
			return localJobLocation{}, fmt.Errorf("enumerate local projects for job %q: %w", jobID, readErr)
		}
		if len(entries) == 0 {
			return localJobLocation{}, fmt.Errorf("enumerate local projects for job %q: directory reader made no progress", jobID)
		}
	}

	sentinel, readErr := dir.ReadDir(1)
	if len(sentinel) > 0 {
		return localJobLocation{}, fmt.Errorf("lookup_limit_exceeded: job %q exceeded %d local project entries", jobID, localJobProjectLookupLimit)
	}
	if errors.Is(readErr, io.EOF) {
		return finishLocalJobLookup(match, haveMatch, retainedErr, jobID)
	}
	if readErr != nil {
		return localJobLocation{}, fmt.Errorf("enumerate local projects for job %q: %w", jobID, readErr)
	}
	return localJobLocation{}, fmt.Errorf("enumerate local projects for job %q: sentinel read made no progress", jobID)
}

func findLocalJobInProject(stateDir, ownerSessionID, jobID string) (localJobLocation, bool, error) {
	path := filepath.Join(schema.SessionWorkDir(stateDir, ownerSessionID), "jobs.jsonl")
	if _, valid, err := ValidateLocalJobJournal(stateDir, path); err != nil {
		return localJobLocation{}, false, fmt.Errorf("read local job %q in project %q: %w", jobID, filepath.Base(stateDir), err)
	} else if !valid {
		return localJobLocation{}, false, nil //nolint:nilerr // invalid layout/missing journal → not found
	}
	// ValidateLocalJobJournal's Lstat narrows the residual TOCTOU window
	// before ReadEvents internally opens the file; do not widen it.
	events, err := jobstore.ReadEvents(path)
	if err != nil {
		return localJobLocation{}, false, fmt.Errorf("read local job %q in project %q: %w", jobID, filepath.Base(stateDir), err)
	}
	record := jobstore.Fold(events)[jobID]
	if record == nil {
		return localJobLocation{}, false, nil
	}
	if record.JobID != jobID || record.OwnerSessionID != ownerSessionID {
		return localJobLocation{}, false, fmt.Errorf("corrupt local job %q in project %q: record coordinates do not match owner %q", jobID, filepath.Base(stateDir), ownerSessionID)
	}
	return localJobLocation{StateDir: stateDir, OwnerSessionID: ownerSessionID, Record: record}, true, nil
}

func finishLocalJobLookup(match localJobLocation, found bool, retainedErr error, jobID string) (localJobLocation, error) {
	if found {
		return match, nil
	}
	// If a sibling bucket had a genuine corruption/unreadability error and
	// the target was not found elsewhere, surface that error instead of
	// masking it as "job not found".
	if retainedErr != nil {
		return localJobLocation{}, retainedErr
	}
	return localJobLocation{}, NotFound(jobID)
}
