package job

import (
	"errors"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/internal/jobstore"
)

var errJobIDAllocationExhausted = errors.New("job ID allocation exhausted")

// MaxOutputRetentionBytes caps one job's retained output bytes and bounds
// scans over that retained output.
const MaxOutputRetentionBytes = 8 * 1024 * 1024

const jobIDAllocationAttempts = 8

func CreateOutput(store *jobstore.Store, dir, sessionID string, limit int64, newJobID func(string) (string, error), createOutput func(string, int64) (*jobstore.OutputStore, error)) (string, string, *jobstore.OutputStore, error) {
	for range jobIDAllocationAttempts {
		jobID, err := newJobID(sessionID)
		if err != nil {
			return "", "", nil, err
		}
		taken, err := store.LoadJob(jobID)
		if err != nil {
			return "", "", nil, err
		}
		if taken != nil {
			continue
		}
		outputPath := filepath.Join(dir, "jobs", jobID+".log")
		output, err := createOutput(outputPath, limit)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", nil, err
		}
		return jobID, outputPath, output, nil
	}
	return "", "", nil, errJobIDAllocationExhausted
}

func TailOutput(output *jobstore.OutputStore, tailBytes int) (string, int64, bool, error) {
	b, total, truncated, err := output.Tail(tailBytes)
	return StringOutputResult(b, total, truncated, err)
}

func StringOutputResult(b []byte, total int64, truncated bool, err error) (string, int64, bool, error) {
	if err != nil {
		return "", total, truncated, err
	}
	return string(b), total, truncated, nil
}

func FullOutput(output *jobstore.OutputStore) (string, int64, bool, error) {
	_, total, _, err := output.Tail(0)
	if err != nil {
		return "", total, false, err
	}
	if total == 0 {
		return "", 0, false, nil
	}
	return TailOutput(output, int(total))
}
