package readhistory

import (
	"crypto/sha256"

	"primeradiant.com/evener/agent/internal/tool"
)

// ComparableReadResult reports whether a successful read_file result carries a
// range that can be compared with earlier reads. A past-EOF notice and an
// unnumbered tail read report no absolute line range, and a clamped read
// withheld parts of long lines that a follow-up limit=1 read must be free to
// fetch without a false repeat hint.
func ComparableReadResult(res *tool.ExecResult) bool {
	return !res.ReadPastEOF && !res.ReadUnnumberedTail && !res.ReadClamped
}

// ReadFromResult builds the Read a comparable read_file result returned: its
// page selector, a valid nonzero line range, and the content hash of the
// recoverable text or, for an image read, the image bytes rather than the
// short header that stands in for them.
func ReadFromResult(res *tool.ExecResult) Read {
	read := Read{Pages: res.ReadPages}
	if len(res.ImageData) > 0 {
		read.Content = sha256.Sum256(res.ImageData)
	} else {
		read.Content = sha256.Sum256([]byte(res.RecoverableOutput))
	}
	if res.ReadStartLine > 0 && res.ReadEndLine >= res.ReadStartLine {
		read.StartLine, read.EndLine = res.ReadStartLine, res.ReadEndLine
	}
	return read
}
