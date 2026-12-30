package jobview

import (
	"encoding/base64"
	"errors"
	"os"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

const (
	jobOutputPageDefaultBytes = 4096
	jobOutputPageMaxBytes     = 65536
)

// ClampPageBytes applies the job output page default and hard limit.
func ClampPageBytes(maxBytes int64) int {
	if maxBytes <= 0 {
		return jobOutputPageDefaultBytes
	}
	if maxBytes > jobOutputPageMaxBytes {
		return jobOutputPageMaxBytes
	}
	return int(maxBytes)
}

// ReadOutputPage checks the log against the record even when the requested
// cursor falls outside the retained range: those errors carry byte totals.
func ReadOutputPage(path string, rec *jobstore.JobRecord, beforeBytes *int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	page, err := readOpenedJobOutput(path, func(f *os.File) (jobstore.OutputWindowSnapshot, error) {
		return jobstore.ReadOutputPageSnapshotFromFile(path, f, beforeBytes, maxBytes)
	})
	if err == nil || errors.Is(err, jobstore.ErrOutputPruned) || errors.Is(err, jobstore.ErrInvalidOffset) {
		if err := checkOutputTotalForRecord(rec, page.FileBytes, page.TotalBytes); err != nil {
			return jobstore.OutputWindowSnapshot{}, err
		}
	}
	return page, err
}

type closedJobStoreError struct {
	wire error
}

func (e closedJobStoreError) Error() string   { return e.wire.Error() }
func (e closedJobStoreError) Unwrap() []error { return []error{e.wire, jobstore.ErrStoreClosed} }

// OutputPageResult projects a page or read error without resolving the job again.
func OutputPageResult(page jobstore.OutputWindowSnapshot, found bool, err error) (appwire.JobOutputPage, bool, error) {
	if err != nil {
		switch {
		case errors.Is(err, jobstore.ErrOutputPruned):
			return appwire.JobOutputPage{}, found, appwire.JobOutputPruned(page.RetainedStart, page.TotalBytes)
		case errors.Is(err, jobstore.ErrInvalidOffset):
			return appwire.JobOutputPage{}, found, appwire.InvalidParams("invalid job output beforeBytes")
		case errors.Is(err, jobstore.ErrStoreClosed):
			return appwire.JobOutputPage{}, found, closedJobStoreError{wire: appwire.Unavailable(err.Error())}
		default:
			return appwire.JobOutputPage{}, found, appwire.Unavailable(err.Error())
		}
	}
	if !found {
		return appwire.JobOutputPage{}, false, nil
	}
	encoding, data := EncodeRawOutputBytes(page.Content)
	return appwire.JobOutputPage{
		OffsetBytes:        page.Start,
		BytesReturned:      int64(len(page.Content)),
		TotalBytes:         page.TotalBytes,
		RetainedStartBytes: page.RetainedStart,
		Encoding:           encoding,
		Data:               data,
	}, true, nil
}

// EncodeRawOutputBytes preserves arbitrary byte windows across JSON encoding.
func EncodeRawOutputBytes(content []byte) (encoding, data string) {
	if utf8.Valid(content) {
		return "utf8", string(content)
	}
	return "base64", base64.StdEncoding.EncodeToString(content)
}
