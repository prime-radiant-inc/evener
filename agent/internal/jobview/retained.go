package jobview

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
)

type LocalSnapshot struct {
	Record       *jobstore.JobRecord
	Content      string
	TotalBytes   int64
	DroppedBytes int64
	Truncated    bool
}

type RetainedTarget struct {
	JobID      string
	Record     *jobstore.JobRecord
	OutputPath string
}

func LocateRetainedTarget(currentStateDir, jobID string) (RetainedTarget, error) {
	location, err := locateLocalJob(currentStateDir, jobID)
	if err != nil {
		return RetainedTarget{}, err
	}
	outputPath := filepath.Join(schema.SessionWorkDir(location.StateDir, location.OwnerSessionID), "jobs", jobID+".log")
	// Reject symlinked job output paths before reading — a symlinked
	// sessions/ dir could expose output from outside the state root.
	if err := filecheck.SymlinkErrorDeep(outputPath, schema.SessionStateRoot(location.StateDir)); err != nil {
		return RetainedTarget{}, fmt.Errorf("read local job %q: %w", jobID, err)
	}
	// Require a regular file: a FIFO or other non-regular non-symlink entry
	// passes the symlink check but blocks the downstream read (FIFO) or
	// returns garbage.
	outInfo, outErr := os.Lstat(outputPath)
	if outErr != nil {
		if errors.Is(outErr, os.ErrNotExist) {
			return RetainedTarget{}, localJobRetainedMissingError(jobID)
		}
		return RetainedTarget{}, fmt.Errorf("read local job %q: output missing: %w", jobID, outErr)
	}
	if !outInfo.Mode().IsRegular() {
		return RetainedTarget{}, fmt.Errorf("read local job %q: output is not a regular file", jobID)
	}
	// Output reads anchor their descriptor walk at projects/ and check identity
	// between their own Lstat and open. They reject symlink replacements below
	// that anchor. A regular-file replacement before that Lstat, or an ancestor
	// swap above projects/, remains outside that check.
	return RetainedTarget{
		JobID:      jobID,
		Record:     location.Record,
		OutputPath: outputPath,
	}, nil
}

func EnvelopeStatus(record *jobstore.JobRecord) string {
	if record != nil && record.Status.IsTerminal() {
		return "terminal"
	}
	return "running"
}

func validateLocalJobRetainedTotal(target RetainedTarget, total int64) error {
	if target.Record != nil && target.Record.Status.IsTerminal() && target.Record.OutputBytes != total {
		return fmt.Errorf(
			"corrupt local job %q: terminal output_bytes %d does not match snapshot total_bytes %d",
			target.JobID, target.Record.OutputBytes, total,
		)
	}
	return nil
}

func localJobRetainedMissingError(jobID string) error {
	return fmt.Errorf("output_unavailable: job %q retained output is missing or pruned", jobID)
}

func localJobRetainedUnreadableError(jobID string) error {
	return fmt.Errorf("output_unavailable: job %q retained output could not be read", jobID)
}

func localJobRetainedChangedError(jobID string) error {
	return fmt.Errorf("output_changed_during_read: job %q", jobID)
}

func localJobRetainedReadError(target RetainedTarget, offset int64, snapshot jobstore.OutputWindowSnapshot, err error) error {
	status := EnvelopeStatus(target.Record)
	switch {
	case errors.Is(err, jobstore.ErrOutputPruned):
		return fmt.Errorf(
			"output_unavailable: job %q offset %d is no longer retained; first available offset is %d",
			target.JobID, offset, snapshot.RetainedStart,
		)
	case errors.Is(err, jobstore.ErrInvalidOffset):
		return fmt.Errorf(
			"invalid_request: offset_bytes %d is beyond EOF %d; valid byte interval is [%d,%d]; job_status=%s",
			offset, snapshot.TotalBytes, snapshot.RetainedStart, snapshot.TotalBytes, status,
		)
	case errors.Is(err, jobstore.ErrOutputChangedDuringRead):
		return localJobRetainedChangedError(target.JobID)
	case errors.Is(err, os.ErrNotExist):
		return localJobRetainedMissingError(target.JobID)
	default:
		return localJobRetainedUnreadableError(target.JobID)
	}
}

func (target RetainedTarget) ReadMetadata() (jobstore.OutputSnapshot, error) {
	snapshot, err := ReadClosedOutput(target.OutputPath, nil, 0, true)
	if errors.Is(err, jobstore.ErrOutputChangedDuringRead) {
		return jobstore.OutputSnapshot{}, localJobRetainedChangedError(target.JobID)
	}
	if errors.Is(err, os.ErrNotExist) {
		return jobstore.OutputSnapshot{}, localJobRetainedMissingError(target.JobID)
	}
	if err != nil {
		return jobstore.OutputSnapshot{}, localJobRetainedUnreadableError(target.JobID)
	}
	if err := validateLocalJobRetainedTotal(target, snapshot.TotalBytes); err != nil {
		return jobstore.OutputSnapshot{}, err
	}
	return snapshot, nil
}

func (target RetainedTarget) ReadWindow(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	snapshot, err := ReadOutputWindow(target.OutputPath, offset, maxBytes)
	if err != nil {
		return snapshot, localJobRetainedReadError(target, offset, snapshot, err)
	}
	if err := validateLocalJobRetainedTotal(target, snapshot.TotalBytes); err != nil {
		return jobstore.OutputWindowSnapshot{}, err
	}
	return snapshot, nil
}

func ReadLocalSnapshot(currentStateDir, jobID string, readBytes int) (LocalSnapshot, error) {
	target, err := LocateRetainedTarget(currentStateDir, jobID)
	if err != nil {
		return LocalSnapshot{}, err
	}
	snapshot, err := ReadClosedOutput(target.OutputPath, nil, readBytes, false)
	if errors.Is(err, jobstore.ErrOutputChangedDuringRead) {
		return LocalSnapshot{}, localJobRetainedChangedError(jobID)
	}
	if errors.Is(err, os.ErrNotExist) {
		return LocalSnapshot{}, localJobRetainedMissingError(jobID)
	}
	if err != nil {
		return LocalSnapshot{}, localJobRetainedUnreadableError(jobID)
	}
	if err := validateLocalJobRetainedTotal(target, snapshot.TotalBytes); err != nil {
		return LocalSnapshot{}, err
	}
	return LocalSnapshot{
		Record:       target.Record,
		Content:      string(snapshot.Content),
		TotalBytes:   snapshot.TotalBytes,
		DroppedBytes: snapshot.RetainedStart,
		Truncated:    snapshot.Truncated,
	}, nil
}
