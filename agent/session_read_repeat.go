package agent

import (
	"crypto/sha256"
	"encoding/json"
	"os"

	"primeradiant.com/evener/agent/internal/readhistory"
	"primeradiant.com/evener/agent/internal/tool"
)

// readFilePath returns the resolved path a read_file call names, or false when
// the call's arguments do not name a path.
func (s *Session) readFilePath(call []byte) (string, bool) {
	var args struct {
		FilePath string `json:"file_path"`
	}
	if json.Unmarshal(call, &args) != nil {
		return "", false
	}
	if args.FilePath == "" {
		return "", false
	}
	return s.resolveFilePath(args.FilePath), true
}

// statReadStamp stats path on the host filesystem. That is the file the read
// sees only because LocalExecutionEnvironment is the sole ExecutionEnvironment;
// an environment whose files live elsewhere must not reuse this stat.
func statReadStamp(path string) (readhistory.Stamp, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return readhistory.Stamp{}, false
	}
	return readhistory.Stamp{Size: info.Size(), ModTime: info.ModTime()}, true
}

// noteReadFileRepeat marks a successful read_file result as unchanged when a
// range the session already read covers the range this read returned from a
// file whose size and mtime still match, then records this read. before is the
// file's stamp taken ahead of the read, so a write racing the read invalidates
// the next compare instead of being hidden by it. A covered read always keeps
// its full content.
func (s *Session) noteReadFileRepeat(path string, before readhistory.Stamp, res *tool.ExecResult) {
	// A past-EOF notice and an unnumbered tail read report no absolute line
	// range, and a clamped read withheld parts of long lines that a follow-up
	// limit=1 read must be free to fetch without a false repeat hint.
	if res.ReadPastEOF || res.ReadUnnumberedTail || res.ReadClamped {
		s.readFilesMu.Lock()
		s.readHistory.SetStamp(path, before)
		s.readFilesMu.Unlock()
		return
	}
	s.mu.Lock()
	turn := s.totalRounds
	s.mu.Unlock()

	read := readhistory.Read{
		Pages:   res.ReadPages,
		Content: sha256.Sum256([]byte(res.RecoverableOutput)),
	}
	if len(res.ImageData) > 0 {
		// The recoverable output of an image read is only its short header;
		// the image bytes are what an unchanged re-read must match.
		read.Content = sha256.Sum256(res.ImageData)
	}
	if res.ReadStartLine > 0 && res.ReadEndLine >= res.ReadStartLine {
		read.StartLine, read.EndLine = res.ReadStartLine, res.ReadEndLine
	}

	s.readFilesMu.Lock()
	unchanged, note := s.readHistory.NoteRead(path, before, turn, read)
	s.readFilesMu.Unlock()
	res.UnchangedSinceTurn = unchanged
	res.Output += note
}

// clearPriorReads forgets every range read before the current uncompacted
// window. It deliberately leaves the read markers and stamps alone: the
// read-before-write guard is about what the session has seen, not what its
// context still holds.
func (s *Session) clearPriorReads() {
	s.readFilesMu.Lock()
	s.readHistory.ClearSpans()
	s.readFilesMu.Unlock()
}
