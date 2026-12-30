package retainedoutput

import "primeradiant.com/evener/agent/internal/jobstore"

func lineStartOffset(lines []string, index int) int64 {
	var offset int64
	for _, line := range lines[:index] {
		offset += int64(len(line) + 1)
	}
	return offset
}

type memorySearchSource struct {
	data          []byte
	retainedStart int64
	largestWindow int
}

func newMemorySearchSource(data []byte, retainedStart int64) *memorySearchSource {
	return &memorySearchSource{data: append([]byte(nil), data...), retainedStart: retainedStart}
}

func (s *memorySearchSource) ReadWindow(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	if maxBytes < 0 {
		return jobstore.OutputWindowSnapshot{}, jobstore.ErrInvalidLimit
	}
	if maxBytes > s.largestWindow {
		s.largestWindow = maxBytes
	}
	total := s.retainedStart + int64(len(s.data))
	if offset < s.retainedStart {
		return jobstore.OutputWindowSnapshot{TotalBytes: total, RetainedStart: s.retainedStart}, jobstore.ErrOutputPruned
	}
	if offset > total {
		return jobstore.OutputWindowSnapshot{TotalBytes: total, RetainedStart: s.retainedStart}, jobstore.ErrInvalidOffset
	}
	end := offset + int64(maxBytes)
	if end < offset || end > total {
		end = total
	}
	startIndex := offset - s.retainedStart
	endIndex := end - s.retainedStart
	return jobstore.OutputWindowSnapshot{
		Content:       append([]byte(nil), s.data[startIndex:endIndex]...),
		Start:         offset,
		End:           end,
		TotalBytes:    total,
		RetainedStart: s.retainedStart,
		Truncated:     s.retainedStart > 0 || offset > s.retainedStart || end < total,
	}, nil
}
