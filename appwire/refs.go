package appwire

import (
	"fmt"
	"strings"
)

// LocalSourceID is the source ID of the controller's own hub in a ref.
const LocalSourceID = "local"

var refPartAllowed = [256]bool{
	'-': true, '.': true,
	'0': true, '1': true, '2': true, '3': true, '4': true,
	'5': true, '6': true, '7': true, '8': true, '9': true,
	'A': true, 'B': true, 'C': true, 'D': true, 'E': true,
	'F': true, 'G': true, 'H': true, 'I': true, 'J': true,
	'K': true, 'L': true, 'M': true, 'N': true, 'O': true,
	'P': true, 'Q': true, 'R': true, 'S': true, 'T': true,
	'U': true, 'V': true, 'W': true, 'X': true, 'Y': true, 'Z': true,
	'_': true,
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true,
	'f': true, 'g': true, 'h': true, 'i': true, 'j': true,
	'k': true, 'l': true, 'm': true, 'n': true, 'o': true,
	'p': true, 'q': true, 'r': true, 's': true, 't': true,
	'u': true, 'v': true, 'w': true, 'x': true, 'y': true, 'z': true,
	'~': true,
}

// ValidRefPart reports whether s is a valid part of an AppWire ref: the
// source ID or thread ID of a "source:thread" string. A part may contain only
// ASCII letters, digits, '.', '_', '~', and '-'.
//
// This is the raw grammar only. Callers that use a part as a URL or filesystem
// segment must apply their own stricter rules: this pattern permits "..", which
// ParseRef rejects in the thread part but not in the source part.
func ValidRefPart(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !refPartAllowed[s[i]] {
			return false
		}
	}
	return true
}

type Ref struct {
	SourceID string `json:"sourceId"`
	ThreadID string `json:"threadId"`
}

func (r Ref) String() string {
	if r.SourceID == "" || r.ThreadID == "" {
		return ""
	}
	return r.SourceID + ":" + r.ThreadID
}

func ParseRef(raw string) (Ref, error) {
	sourceID, threadID, ok := strings.Cut(raw, ":")
	if !ok || !ValidRefPart(sourceID) || !ValidRefPart(threadID) {
		return Ref{}, fmt.Errorf("invalid ref %q", raw)
	}
	if strings.Contains(threadID, "..") {
		return Ref{}, fmt.Errorf("invalid ref %q", raw)
	}
	return Ref{SourceID: sourceID, ThreadID: threadID}, nil
}

// LocalRef returns the ref of one of the controller's own sessions.
func LocalRef(threadID string) Ref {
	return Ref{SourceID: LocalSourceID, ThreadID: threadID}
}
