package activityquery

import (
	"crypto/hmac"
	"errors"
	"io"
	"os"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

type Source struct {
	Info   os.FileInfo
	Tail   []byte
	Offset int64
}
type JobIndex struct {
	Version uint64

	Pending         []jobstore.Event
	pendingEnds     []int64
	pendingComplete bool
	pendingPosition int

	Source          Source
	Cursor          jobstore.PageCursor
	Jobs            map[string]*jobstore.JobRecord
	Watches         map[string]*jobstore.WatchRecord
	Configs         map[string]*jobstore.WatchConfigSnapshot
	Created         map[string]time.Time
	creationOffsets map[string]int64
	jobKeys         []Key
	watchKeys       []Key
	delivered       map[string]bool
	DeliveryTimes   map[string][]string
	DeliveryCounts  map[string]int
	Ended           []string
	Complete        bool
	// Established proves a complete fold in the current source incarnation,
	// even while a later append is being folded in bounded steps.
	Established bool
	// Admission is the newest delegate admission when this fold was opened. A
	// descendant admitted after it began its journal later than this source.
	Admission uint64
}

// Source checks follow the existing foldcache incarnation rule: file identity,
// shrinkage, and a small tail probe. Ordinary appends retain the epoch. Like
// foldcache, an earlier rewrite reproducing the sampled tail is not detected.
func (index *Index) CheckSource(path string, source *Source, scanned os.FileInfo) (os.FileInfo, error) {
	if scanned != nil && !os.SameFile(source.Info, scanned) {
		index.Reset()
		return nil, appwire.SessionActivityCursorStale()
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if source.Info != nil {
			index.Reset()
			return nil, appwire.SessionActivityCursorStale()
		}
		return nil, nil
	}
	if err != nil {
		return nil, SourceReadError("session activity source unavailable", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, SourceReadError("session activity source unavailable", err)
	}
	if info.IsDir() {
		return nil, SourceUnavailable("session activity source is not readable as a file")
	}
	changed := source.Info != nil && (!os.SameFile(source.Info, info) || info.Size() < source.Offset)
	if !changed && len(source.Tail) > 0 {
		probe := make([]byte, len(source.Tail))
		n, readErr := file.ReadAt(probe, source.Offset-int64(len(probe)))
		index.RawBytes += uint64(n)
		if _, pathError := errors.AsType[*os.PathError](readErr); pathError {
			return nil, SourceReadError("session activity source unavailable", readErr)
		}
		changed = readErr != nil || n != len(probe) || !hmac.Equal(probe, source.Tail)
	}
	if changed {
		index.Reset()
		return nil, appwire.SessionActivityCursorStale()
	}
	source.Info = info
	return info, nil
}
func (index *Index) captureTail(path string, source *Source, offset int64) error {
	count, err := readTail(path, source, offset)
	index.RawBytes += uint64(count)
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, io.EOF) {
		index.Reset()
		return appwire.SessionActivityCursorStale()
	}
	return SourceReadError("session activity source unavailable", err)
}
func readTail(path string, source *Source, offset int64) (int, error) {
	n := min(offset, 64)
	if n == 0 {
		source.Offset = offset
		source.Tail = nil
		return 0, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	tail := make([]byte, int(n))
	count, err := file.ReadAt(tail, offset-n)
	if err == nil {
		source.Offset = offset
		source.Tail = tail
	}
	return count, err
}

// Filesystem access can recover without replacing activity authority. Corrupt
// or unrepresentable stored data remains unavailable until the source changes.
func SourceReadError(message string, cause error) appwire.WireError {
	if _, pathError := errors.AsType[*os.PathError](cause); pathError && !errors.Is(cause, os.ErrNotExist) {
		return SourceUnavailable(message)
	}
	return appwire.Unavailable(message)
}
func SourceUnavailable(message string) appwire.WireError {
	return appwire.WireError{Code: appwire.CodeUnavailable, Message: message, Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorActionUnavailable, RetryDisposition: appwire.RetryDispositionAutomatic}}
}
