package execenv

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"primeradiant.com/evener/agent/internal/runetrim"
)

// rgTailRecords is how many of a stream's last complete records the rg arm's
// capture keeps, so a truncated search still shows how the match stream ends.
const rgTailRecords = 5

// rgTailSlotBytes caps one tail record: a matching line can be as long as the
// per-file read cap, so a slot keeps the record's first rgTailSlotBytes and
// states the size of the rest rather than retaining it.
const rgTailSlotBytes = 16 << 10

// rgTailWindowBytes is the raw tail the capture retains: one record more than it
// presents, so the last rgTailRecords complete records are whole inside the
// window even when every one of them sits at the slot cap. The window may open
// inside a record, whose bytes before the next record boundary are a fragment
// and are never presented.
const rgTailWindowBytes = (rgTailRecords + 1) * rgTailSlotBytes

// grepFailureSummaryBytes bounds the one-line failure summary shown for a
// failed search, including any trailing ellipsis. grepFailureDetailBytes caps
// the stderr/error prefix sanitized so multi-megabyte diagnostics do no more
// than a small amount of work.
const (
	grepFailureSummaryBytes = 512
	grepFailureDetailBytes  = 4 << 10
)

// rgCapture is the rg search arm's stdout sink: it keeps the stream's first
// capBytes byte-exact and, past that cap, a rolling window of the stream's tail.
// Memory is bounded by construction — capBytes and rgTailWindowBytes — so no
// capture, emit or parse step grows with ripgrep's output.
//
// It bounds the stream; it does not choose records. A stream that fits whole is
// retained whole, and what the cap leaves out is disclosed to the caller rather
// than repaired, so the retained subset of a truncated search carries no
// cross-run guarantee (a documented non-requirement).
//
// One copier owns a capture from Start until the exec joins it, so no method
// needs a lock.
// rgFraming is where the rolling window's first byte sits in ripgrep's record
// stream. Content alone cannot tell a payload tail from a pathname tail — a
// pathname may hold a newline, and what follows that newline can look exactly
// like the next record's start — so the capture, which saw every byte, tracks
// this as the window advances and the view resumes from it.
type rgFraming int

const (
	// frameRecordStart: the window's first byte begins a record.
	frameRecordStart rgFraming = iota
	// framePath: inside a record's pathname, before the NUL that ends it.
	framePath
	// framePayload: past the path's NUL, before the line that ends the record.
	framePayload
	// framePathless: inside a line that frames no path.
	framePathless
)

type rgCapture struct {
	capBytes  int
	filesOnly bool   // a files_with_matches record ends at its NUL, with no line
	prefix    []byte // the searched directory's path-separator-terminated prefix

	head   []byte // the stream's first capBytes, byte-exact
	window []byte // rolling: the last rgTailWindowBytes bytes written past the cap
	total  int
	over   bool
	// headHasMatch records whether the complete head contains a complete
	// usable match, so the stop rule only fires once retained output can show
	// one rather than only context or a fragment.
	headHasMatch bool

	// frame is the framing at the logical window's first byte: the capture
	// tracks it over every byte the window has slid past, so the view knows
	// where it opens instead of guessing from the window's content.
	frame rgFraming
	// unitHead is the current unit's opening bytes, enough to tell a record whose
	// pathname it is from a line that frames no path; no longer than the prefix.
	unitHead []byte

	// stop, when non-nil, cancels the search once the retained cap plus its
	// tail window have arrived and a complete match is retained, so rg stops
	// producing output past the bound.
	stop       func()
	capReached bool
	oneFile    bool
	// hasMatch classifies complete records with the search's output mode; nil
	// treats any complete record as a match for direct capture tests.
	hasMatch func(string) bool
}

// newRgCapture returns a capture bounded at capBytes. A non-positive cap falls
// back to the production default rather than silently removing the bound.
func newRgCapture(dir string, filesOnly bool, capBytes int) *rgCapture {
	if capBytes <= 0 {
		capBytes = maxCapturedOutputBytes
	}
	return &rgCapture{
		capBytes:  capBytes,
		filesOnly: filesOnly,
		prefix:    []byte(strings.TrimSuffix(dir, string(filepath.Separator)) + string(filepath.Separator)),
	}
}

// Write consumes the stream, always reporting a full write: a full pipe would
// stall the child until the command timeout.
func (c *rgCapture) Write(p []byte) (int, error) {
	written := len(p)
	if c.stop != nil && c.capReached {
		return written, nil
	}
	c.total += written
	wasOver := c.over
	if !c.over {
		if room := c.capBytes - len(c.head); room > 0 {
			n := min(len(p), room)
			c.head = append(c.head, p[:n]...)
			// The tracker follows the head to the cap, so when the window opens
			// it already describes that first byte.
			c.trackFraming(p[:n])
			p = p[n:]
		}
		c.over = len(c.head) >= c.capBytes
		if c.over && !wasOver {
			if records := completeGrepRecords(c.head, c.prefix, c.filesOnly, c.oneFile); records != "" {
				c.headHasMatch = c.hasMatch == nil || c.hasMatch(records)
			}
		}
	}
	if len(p) > 0 && c.over {
		c.window = append(c.window, p...)
		if extra := len(c.window) - rgTailWindowBytes; extra > 0 {
			// The bytes the trim discards are exactly what the new window start
			// has passed, so the state stays in sync with one bounded scan.
			c.trackFraming(c.window[:extra])
			c.window = append(c.window[:0], c.window[extra:]...)
		}
	}
	if c.stop != nil && c.total >= c.capBytes+rgTailWindowBytes && c.hasCompleteMatch() {
		c.capReached = true
		c.stop()
	}
	return written, nil
}

// hasCompleteMatch reports whether retained output holds a complete usable
// match: a complete match in the head or a resynchronized complete match record
// in the rolling tail window. Context-only records do not satisfy it.
func (c *rgCapture) hasCompleteMatch() bool {
	if c.headHasMatch {
		return true
	}
	if len(c.window) == 0 {
		return false
	}
	window := c.window[resync(c.window, c.filesOnly, c.frame):]
	records := completeGrepRecords(window, c.prefix, c.filesOnly, c.oneFile)
	if records == "" {
		return false
	}
	return c.hasMatch == nil || c.hasMatch(records)
}

// capped reports that the search was stopped because the capture had already
// received the retained cap plus its tail window with a complete match.
func (c *rgCapture) capped() bool { return c.capReached }

// trackFraming advances the framing state over bytes the window's start has
// passed. A record is its pathname up to a NUL and then its line; a pathname may
// hold newlines, which is why a newline inside one does not end it, and a line
// that opens without the directory prefix frames no path at all.
//
// The hot states advance by IndexByte rather than per byte: a payload or
// pathless line runs to its newline, and a pathname whose head is complete
// runs to its NUL, both in one scan over the bytes between. Only the states a
// record actually transitions through see single bytes — the record's first
// byte, and the pathname's opening head — so the per-byte switch no longer
// prices every byte of an oversized stream.
func (c *rgCapture) trackFraming(p []byte) {
	for i := 0; i < len(p); {
		switch c.frame {
		case frameRecordStart:
			b := p[i]
			i++
			c.unitHead = append(c.unitHead[:0], b)
			switch {
			case b == 0:
				c.frame = framePayload // no path at all before this NUL
			case !c.unitHeadIsPath():
				c.frame = framePathless
			default:
				c.frame = framePath
			}
		case framePath:
			if len(c.unitHead) < len(c.prefix) {
				// The pathname's head is still accumulating: one byte at a time,
				// because each byte can end the path or rule it out.
				b := p[i]
				i++
				if b == 0 {
					// A files-only record is its path and NUL: the NUL ends it, so
					// the state moves straight to the next record's start.
					if c.filesOnly {
						c.frame = frameRecordStart
					} else {
						c.frame = framePayload
					}
					continue
				}
				c.unitHead = append(c.unitHead, b)
				if !c.unitHeadIsPath() {
					c.frame = framePathless
				}
				continue
			}
			// The head is complete, so nothing before the NUL can change the
			// state: scan for it in one go.
			nul := bytes.IndexByte(p[i:], 0)
			if nul < 0 {
				i = len(p) // the pathname continues into the next write
				continue
			}
			i += nul + 1
			if c.filesOnly {
				c.frame = frameRecordStart
			} else {
				c.frame = framePayload
			}
		case framePayload, framePathless:
			nl := bytes.IndexByte(p[i:], '\n')
			if nl < 0 {
				i = len(p) // the line continues into the next write
				continue
			}
			i += nl + 1
			c.frame = frameRecordStart
		}
	}
}

// unitHeadIsPath reports whether the current unit still opens like the searched
// directory, so it can be a pathname rather than a pathless line.
func (c *rgCapture) unitHeadIsPath() bool {
	return bytes.HasPrefix(c.prefix, c.unitHead)
}

// heldBytes is what the capture holds, for its own accounting ceiling.
func (c *rgCapture) heldBytes() int { return len(c.head) + len(c.window) }

// partialHead returns the complete records retained at the start of a stream
// interrupted by a timeout. Unlike a completed capture, an interrupted final
// record below the byte cap is still a fragment and is left out.
func (c *rgCapture) partialHead(filesOnly, oneFile bool) string {
	return completeGrepRecords(c.head, c.prefix, filesOnly, oneFile)
}

// partialWindow returns the complete records in the rolling tail window, after
// resynchronizing past the fragment the window opens inside.
func (c *rgCapture) partialWindow(filesOnly, oneFile bool) string {
	if len(c.window) == 0 {
		return ""
	}
	b := c.window[resync(c.window, filesOnly, c.frame):]
	return completeGrepRecords(b, c.prefix, filesOnly, oneFile)
}

// partialContiguous joins the head and tail window when no bytes between them
// were dropped, recovering a complete record that straddles the retained-byte
// boundary instead of trimming each half independently.
func (c *rgCapture) partialContiguous(filesOnly, oneFile bool) (string, bool) {
	if len(c.window) == 0 || len(c.head)+len(c.window) != c.total {
		return "", false
	}
	joined := make([]byte, 0, len(c.head)+len(c.window))
	joined = append(joined, c.head...)
	joined = append(joined, c.window...)
	return completeGrepRecords(joined, c.prefix, filesOnly, oneFile), true
}

// completeGrepRecords cuts b back to its last complete rg record. A single
// named files-only target ends at its NUL terminator, while other named
// targets use pathless newline framing through rgRecordEnds.
func completeGrepRecords(b, prefix []byte, filesOnly, oneFile bool) string {
	if len(b) == 0 {
		return ""
	}
	if oneFile && filesOnly {
		if nul := bytes.LastIndexByte(b, 0); nul >= 0 {
			return string(b[:nul+1])
		}
		return ""
	}
	return string(b[:lastRecordEnd(b, prefix, filesOnly)])
}

// grepFailureSummary turns a failed search's stderr, or its error when
// sanitized stderr has no detail, into one bounded readable line with control
// and format bytes removed.
func grepFailureSummary(stderr string, err error) string {
	detail := sanitizeGrepFailureDetail(runetrim.Cut(stderr, grepFailureDetailBytes))
	if detail == "" && err != nil {
		detail = sanitizeGrepFailureDetail(runetrim.Cut(err.Error(), grepFailureDetailBytes))
	}
	summary := "grep failed"
	if detail != "" {
		summary += ": " + detail
	}
	if len(summary) > grepFailureSummaryBytes {
		summary = runetrim.Cut(summary, grepFailureSummaryBytes-len("...")) + "..."
	}
	return summary
}

func sanitizeGrepFailureDetail(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// rgCaptureView is what a completed search reads from its capture: the head cut
// back to its last complete record, the stream's last complete records, the
// SOURCE bytes those two hold, and how many stream bytes neither holds.
type rgCaptureView struct {
	head     string
	tail     []string
	retained int
	omitted  int
	// cut is how many tail records are longer than one slot and are presented cut
	// to it. It is not the same as an omission: a cut records the record's own
	// tail, while omitted counts stream bytes neither the head nor the records
	// hold.
	cut int
}

// wholeStream is the head and the tail as one stream when the capture holds every
// byte of it and no slot was cut, else "". Nothing was left out, so a caller
// parses it as a complete result: the tail's records are the stream's own final
// ones, and there is no omission to disclose.
func (v rgCaptureView) wholeStream() string {
	if v.omitted != 0 || v.cut > 0 {
		return ""
	}
	return v.head + strings.Join(v.tail, "")
}

// view cuts the capture into the bytes a search can present, using the record
// framing ripgrepOutputLines reads. The head ends where the stream was cut, which
// is mid-record, so it is cut back to its last complete record rather than
// presenting a fragment as a result.
func (c *rgCapture) view(filesOnly bool) rgCaptureView {
	head := c.head
	if c.over {
		head = head[:lastRecordEnd(head, c.prefix, filesOnly)]
	}
	// Where the window opens is the tracker's to say (see rgFraming): the state
	// it carries is exactly that position's, however the window has moved.
	tail, tailBytes, cut := tailRecords(c.window, c.prefix, filesOnly, c.frame)
	// A capped slot carries synthetic omission text, which is not stream bytes:
	// counting the slots instead of their records understates the omission, and
	// once the slots' text outweighs what was really dropped the count goes
	// NEGATIVE — which the caller reads as "nothing was left out" and suppresses
	// the disclosure entirely.
	retained := len(head) + tailBytes
	return rgCaptureView{
		head:     string(head),
		tail:     tail,
		retained: retained,
		omitted:  c.total - retained,
		cut:      cut,
	}
}

// rgRecordEnds is the end offset of every complete record in b, in the framing
// ripgrepOutputLines reads: a path — which may hold newlines — up to the NUL that
// ends it, then the payload line up to its newline (a files-only record ends at
// its NUL); any bytes that do not start a path are a pathless line up to its
// newline. Bytes after the last end are a partial record. A prefix of the
// searched directory is not a pathless line, so a chunk boundary inside the
// prefix waits rather than splitting a record there.
func rgRecordEnds(b, prefix []byte, filesOnly bool) []int {
	var ends []int
	for i := 0; i < len(b); {
		end := nextRgRecordEnd(b, prefix, filesOnly, i)
		if end == 0 {
			break
		}
		ends = append(ends, end)
		i = end
	}
	return ends
}

// lastRecordEnd is where the last complete record in b ends, or 0 when b holds
// none.
func lastRecordEnd(b, prefix []byte, filesOnly bool) int {
	last := 0
	for i := 0; i < len(b); {
		end := nextRgRecordEnd(b, prefix, filesOnly, i)
		if end == 0 {
			break
		}
		last, i = end, end
	}
	return last
}

// nextRgRecordEnd returns the end offset of the first complete record at or
// after i, or 0 when the remaining bytes do not complete one.
func nextRgRecordEnd(b, prefix []byte, filesOnly bool, i int) int {
	if i >= len(b) {
		return 0
	}
	rest := b[i:]
	if bytes.HasPrefix(rest, prefix) || bytes.HasPrefix(prefix, rest) {
		nul := bytes.IndexByte(rest, 0)
		if nul < 0 {
			return 0 // the path has not ended: nothing here is a complete record
		}
		if filesOnly {
			return i + nul + 1
		}
		nl := bytes.IndexByte(rest[nul+1:], '\n')
		if nl < 0 {
			return 0 // the payload line has not ended
		}
		return i + nul + nl + 2
	}
	nl := bytes.IndexByte(rest, '\n')
	if nl < 0 {
		return 0
	}
	return i + nl + 1
}

// tailRecords is the last rgTailRecords complete records in b, in stream order,
// each bounded by capTailSlot, with the SOURCE bytes those records occupy and
// whether any record was cut to its slot. b opens wherever the cap tripped, at
// the framing state frame describes, so it is resynchronized to the first
// complete record there: the bytes before that boundary are a fragment of a
// record that started earlier and are left out.
func tailRecords(b, prefix []byte, filesOnly bool, frame rgFraming) (slots []string, source, cut int) {
	b = b[resync(b, filesOnly, frame):]
	ends := rgRecordEnds(b, prefix, filesOnly)
	if len(ends) == 0 {
		return nil, 0, 0
	}
	var recs [][]byte
	for i, end := range ends {
		start := 0
		if i > 0 {
			start = ends[i-1]
		}
		recs = append(recs, b[start:end])
	}
	if len(recs) > rgTailRecords {
		recs = recs[len(recs)-rgTailRecords:]
	}
	slots = make([]string, 0, len(recs))
	for _, rec := range recs {
		source += len(rec)
		// The record's own size decides: comparing the slot's length against the
		// record's misses a record whose dropped part is exactly as wide as the
		// marker that replaces it (rgTailSlotBytes+28 gets a 28-byte marker).
		if len(rec) > rgTailSlotBytes {
			cut++
		}
		slots = append(slots, capTailSlot(rec))
	}
	return slots, source, cut
}

// resync drops the bytes of a window that opens inside a record, returning the
// offset of the first complete record. The framing state says where the window
// opens — the one fact its content cannot supply, since a pathname may hold a
// newline and what follows it can look exactly like the next record's start.
// A window opening at a record start keeps everything; a pathname tail is
// dropped through the NUL that ends it and the line after that NUL; a payload
// tail ends at its own newline, which comes before the window's first NUL (that
// NUL belongs to the next record); a pathless line ends at its newline.
func resync(b []byte, filesOnly bool, frame rgFraming) int {
	switch frame {
	case frameRecordStart:
		return 0
	case framePayload, framePathless:
		if nl := bytes.IndexByte(b, '\n'); nl >= 0 {
			return nl + 1
		}
		return len(b)
	default: // framePath
		if nul := bytes.IndexByte(b, 0); nul >= 0 {
			if filesOnly {
				return nul + 1
			}
			if nl := bytes.IndexByte(b[nul+1:], '\n'); nl >= 0 {
				return nul + nl + 2
			}
		}
		return len(b) // no record ends inside the window
	}
}

// capTailSlot bounds one tail record: past the slot cap it keeps the record's
// first rgTailSlotBytes and states the size of the rest, so the slot is bounded
// and says so.
func capTailSlot(rec []byte) string {
	if len(rec) <= rgTailSlotBytes {
		return string(rec)
	}
	// The slot cap is an arbitrary byte offset, so the prefix it keeps can end
	// inside a rune; trim the orphaned fragment and state the bytes actually
	// dropped, which is then a byte or two past the nominal cap.
	prefix := runetrim.TrimTrailingPartial(rec[:rgTailSlotBytes])
	return string(prefix) + fmt.Sprintf(outputOmissionMarker, len(rec)-len(prefix))
}

// rgTailNote is the disclosure block's tail: what the cap did to the stream, then
// the last records it held, so a truncated search shows both ends of the match
// stream. What it states depends on what happened — an omission marker claims
// bytes were left out, so a capture that omitted none states its cut slots
// instead. It rides in the note, never among the result rows, so the tool's "at
// most max_results rows" promise holds whatever the cap dropped.
func rgTailNote(view rgCaptureView, capped bool) string {
	if len(view.tail) == 0 {
		return ""
	}
	var b strings.Builder
	if view.omitted > 0 {
		// The established omission marker, with the bytes the cap left out.
		fmt.Fprintf(&b, "%s\n", strings.Trim(fmt.Sprintf(outputOmissionMarker, view.omitted), "\n"))
	} else {
		fmt.Fprintf(&b,
			"the byte cap tripped and left nothing out; %d tail record(s) longer than the %d-byte slot are cut at the slot:\n",
			view.cut, rgTailSlotBytes)
	}
	if capped {
		fmt.Fprintf(&b, "the last %d records collected before the search stopped:", len(view.tail))
	} else {
		fmt.Fprintf(&b, "the stream's last %d records:", len(view.tail))
	}
	for _, slot := range view.tail {
		b.WriteString("\n")
		b.WriteString(strings.TrimSuffix(slot, "\n"))
	}
	return b.String()
}
