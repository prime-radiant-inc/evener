package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/lineend"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

// Shared-notes store: note normalization/clamping and the session URL list.
// Every method holds s.mu while touching session state, mirroring setPinnedNote
// (agent/session_self_compact.go); callers persist through the existing
// meta-save path (maybeAutoSave → Meta) after a change.

const (
	sessionNoteMaxRunes = 1000
	sessionURLMax       = 50
	sessionURLMaxLen    = 2048
	sessionLabelMaxLen  = 280
)

// ReadCanonicalHumanNote reads committed human-note authority without writing
// or recovering the journal. present distinguishes an explicit clear from a
// snapshot that does not yet own the note. There is no metadata import fallback.
func ReadCanonicalHumanNote(stateDir, sessionID string) (note string, present bool, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return "", false, err
	}
	snapshot, err := loadClientMutationSnapshotFS(afero.NewOsFs(), stateDir, sessionID)
	if err != nil {
		return "", false, err
	}
	if snapshot.HumanNote == nil {
		return "", false, nil
	}
	return *snapshot.HumanNote, true, nil
}

// notesHumanNoteEscapedKeyProbes are the escape spellings that could hide the
// human-note key. An escaped ASCII character is written "\u00XX" with either hex
// case, so any escaped spelling of the key contains one of these.
var notesHumanNoteEscapedKeyProbes = func() [][]byte {
	probes := make([][]byte, 0, 2*len(notesHumanNoteFieldKey))
	for _, r := range notesHumanNoteFieldKey {
		if r == '"' {
			continue
		}
		probes = append(probes, []byte(fmt.Sprintf(`\u%04x`, r)), []byte(fmt.Sprintf(`\u%04X`, r)))
	}
	return probes
}()

// containsEscapedNotesKey reports whether the document contains an escape that
// could spell part of the human-note key. Every probe contains a backslash byte,
// so a document with no backslash byte cannot hold any escape spelling and the
// probe loop is skipped after one single-byte scan. A document that does contain
// a backslash pays one extra single-byte pass before the probes.
func containsEscapedNotesKey(data []byte) bool {
	if bytes.IndexByte(data, '\\') < 0 {
		return false
	}
	for _, probe := range notesHumanNoteEscapedKeyProbes {
		if bytes.Contains(data, probe) {
			return true
		}
	}
	return false
}

// notesHumanNoteFieldKey is the persisted snapshot's JSON key for the canonical
// human note, as a quoted byte literal so the reader's absence pre-filter looks
// for the field rather than for the word appearing inside some string value.
const notesHumanNoteFieldKey = `"human_note"`

// ReadPersistedHumanNote extracts the top-level human_note value from a
// session's persisted mutation snapshot without decoding the journal or
// validating the snapshot. It exists for the hub's read-only past-session
// roster, which projects one note per entry and must not pay a full
// snapshot decode and validation per entry. ReadCanonicalHumanNote remains the
// strict authority for every caller that can act on a note; the roster only
// displays it.
//
// The tolerated rejections are deliberate and bounded to display: the document
// may carry unknown fields, a version or session_id the strict validator
// refuses, a journal or later fields that do not decode, or trailing bytes
// after the top-level object, and the first top-level human_note wins even if
// the strict decoder would take a later duplicate. Nothing after the value it
// finds is examined — that is what keeps the read cheap on journal-sized
// documents — so a note this reader returns is a projection, never authority.
//
// An absent snapshot file, a document that never spells the key, or a
// null human_note all return ("", false, nil): each of those cannot carry a
// note, so the roster reads them the same way. A document that does carry the
// key but fails to parse at or before the value, or whose human_note is not a
// string or null, returns an error.
func ReadPersistedHumanNote(stateDir, sessionID string) (note string, present bool, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return "", false, err
	}
	if stateDir == "" {
		return "", false, nil
	}
	data, err := afero.ReadFile(afero.NewOsFs(), clientMutationFilePath(stateDir, sessionID))
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read client mutation snapshot: %w", err)
	}
	// Absence is decided by the key's bytes rather than by parsing: a document
	// that never spells the top-level key cannot carry a note, so the roster
	// answers "no canonical note" from one scan of the bytes instead of a walk
	// over every value after the key's position. The roster pays this read once
	// per past entry and the absent case is the common one, which is why the
	// walk was worth removing. A false positive (the spelling inside some string
	// value) costs only the walk this used to do unconditionally.
	// The pre-filter trusts the key's bytes unless the document could spell the
	// key escaped: "\u0068uman_note" is a valid JSON spelling of the same key and
	// the strict reader decodes it, so the probes below look for an escape of any
	// character the key is made of and only then fall through to the token walk.
	// Escapes for quotes, newlines and the HTML-sensitive characters (\u0022,
	// \u003c, \u003e, \u0026) are not probes, so an ordinary journal keeps the
	// fast path.
	if !bytes.Contains(data, []byte(notesHumanNoteFieldKey)) && !containsEscapedNotesKey(data) {
		return "", false, nil
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	open, err := decoder.Token()
	if err != nil {
		return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
	}
	if delim, ok := open.(json.Delim); !ok || delim != '{' {
		return "", false, errors.New("decode client mutation snapshot: top-level value is not an object")
	}
	// skipValue consumes one complete JSON value without materializing it. It is
	// a closure rather than a package helper so no other caller can skip a value
	// that needs the strict decode.
	skipValue := func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		if delim != '{' && delim != '[' {
			return fmt.Errorf("unexpected delimiter %v", delim)
		}
		depth := 1
		for depth > 0 {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			if delim, ok := token.(json.Delim); ok {
				switch delim {
				case '{', '[':
					depth++
				case '}', ']':
					depth--
				}
			}
		}
		return nil
	}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
		}
		if key, _ := keyToken.(string); key == "human_note" {
			var value *string
			if err := decoder.Decode(&value); err != nil {
				return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
			}
			if value == nil {
				return "", false, nil
			}
			// The roster renders what this returns and never goes through a
			// Session, so the load-path strip has to happen here too.
			return stripTextControls(*value), true, nil
		}
		if err := skipValue(); err != nil {
			return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
		}
	}
	// Consume the closing brace: a document truncated before it must read as an
	// error, not as an absence, and More() cannot tell the two apart.
	closing, err := decoder.Token()
	if err != nil {
		return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
	}
	if delim, ok := closing.(json.Delim); !ok || delim != '}' {
		return "", false, errors.New("decode client mutation snapshot: top-level object does not close")
	}
	return "", false, nil
}

// normalizeLabel normalizes a URL label, which is single-line: it strips
// terminal control characters, collapses every run of whitespace (newlines
// included) to one space, and clamps the result with clampNoteRunes.
//
// The strip runs before the collapse and leaves the whitespace controls for it:
// stripping those first would join words ("a\nb" would store "ab"), and
// stripping after the collapse would leave a double space wherever a control sat
// between two spaces ("a \x1b b" would store "a  b"). What the strip removes is
// what the collapse cannot consume — ESC, DEL, the C1 introducers — which carry
// no meaning as note content while stored notes, labels, and URLs are printed by
// terminals (the TUI details drawer, the transcript's human-note echo, the notes
// tool output).
func normalizeLabel(text string) string {
	text = stripNoteControls(text)
	return clampNoteRunes(strings.Join(strings.Fields(text), " "))
}

// clampNoteRunes cuts text to at most sessionNoteMaxRunes Unicode characters.
func clampNoteRunes(text string) string {
	runes := []rune(text)
	if len(runes) > sessionNoteMaxRunes {
		return string(runes[:sessionNoteMaxRunes])
	}
	return text
}

// normalizeWhiteboard is the rule for both session whiteboards, which are short
// texts in lines (the agent's is a paragraph, a "Now:" line and "Next:" lines).
// It strips terminal controls as normalizeLabel does, turns CRLF and CR into LF,
// collapses whitespace within each line to single spaces and trims the line,
// drops leading and trailing blank lines, keeps at most one blank line in a
// row, and clamps to sessionNoteMaxRunes Unicode characters, trimming a space or
// line break the clamp leaves at the end. The result normalizes to itself.
func normalizeWhiteboard(text string) string {
	text = stripNoteControls(text)
	text = lineend.Normalize(text)
	var lines []string
	blankPending := false
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			// Only a blank line between two text lines survives, so one at the
			// start is never pending and one at the end is never written.
			blankPending = len(lines) > 0
			continue
		}
		if blankPending {
			lines = append(lines, "")
			blankPending = false
		}
		lines = append(lines, line)
	}
	// The joined lines never end in a space or line break, but a clamp can cut
	// at one; trimming it keeps the stored value normalizing to itself, so an
	// unchanged re-save does not count as an edit.
	return strings.TrimRight(clampNoteRunes(strings.Join(lines, "\n")), " \n")
}

// stripNoteControls removes every non-whitespace control character from text
// bound for stored notes state or a terminal, leaving the whitespace controls
// to the caller's collapse. It is the write-path rule and the load-path rule in
// one place: values persisted before the strip existed are normalized when they
// are read back again (the restore path, the mutation-snapshot load, and the
// roster's own reader), so a legacy note cannot reach a terminal.
func stripNoteControls(text string) string {
	if !strings.ContainsFunc(text, isNoteControl) {
		return text
	}
	return strings.Map(func(r rune) rune {
		if isNoteControl(r) {
			return -1
		}
		return r
	}, text)
}

// sanitizeRestoredURLs normalizes a persisted URL list on load. Labels are note
// text and are normalized like one, and a URL's own control characters are
// stripped: canonicalSessionURL refuses such input today, so only rows written
// before that check can carry any.
func sanitizeRestoredURLs(urls []schema.SessionURL) []schema.SessionURL {
	if len(urls) == 0 {
		return nil
	}
	sanitized := make([]schema.SessionURL, 0, len(urls))
	for _, entry := range urls {
		// A URL and its id are single tokens printed inline by the drawer and the
		// notes tool output, and neither ever went through the note collapse, so
		// every control goes here, whitespace controls included — the note rule
		// leaves those back for a collapse that these values never see.
		entry.URL = stripDisplayControls(entry.URL)
		entry.ID = stripDisplayControls(entry.ID)
		// Only controls are removed on the way in: the load path must not reshape
		// what was persisted (a label already carries the write path's collapse).
		entry.Label = stripTextControls(entry.Label)
		sanitized = append(sanitized, entry)
	}
	return sanitized
}

// stripDisplayControls removes every control character from a value displayed as
// a single token (a URL, an entry id): unlike stripNoteControls it keeps nothing
// back for a whitespace collapse, because there are no meaningful whitespace runs
// to preserve in those values.
func stripDisplayControls(text string) string {
	if !strings.ContainsFunc(text, unicode.IsControl) {
		return text
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
}

// stripTextControls removes every control character except the newline that gives
// stored text its shape. It is the load-path rule for text re-served to a model
// or a terminal: unlike stripNoteControls it also removes the whitespace controls
// (C1 NEL, for one) that no later collapse consumes on those paths, and unlike
// stripDisplayControls it keeps line structure for multi-line text.
func stripTextControls(text string) string {
	if !strings.ContainsFunc(text, isTextControl) {
		return text
	}
	var stripped strings.Builder
	stripped.Grow(len(text))
	for _, r := range text {
		switch {
		case r == '\n':
			stripped.WriteRune(r)
		case r == '\r':
			// Dropped rather than spaced: a CRLF pair must not leave a trailing
			// space behind on the line.
		case unicode.IsControl(r) && unicode.IsSpace(r):
			// A whitespace control (tab, NEL (U+0085), vertical tab) keeps words
			// apart as a space instead of gluing them together.
			stripped.WriteByte(' ')
		case unicode.IsControl(r):
			// Every other control goes.
		default:
			stripped.WriteRune(r)
		}
	}
	return stripped.String()
}

// isTextControl reports whether r is a control character that must not survive
// into re-served text: every control except the newline.
func isTextControl(r rune) bool {
	return unicode.IsControl(r) && r != '\n'
}

// SanitizeNoteTextForDisplay strips the control characters that must not reach a
// client that renders notes text — the hub's past-session projection, whose
// payload the TUI prints directly. It is the same rule the agent's own load paths
// apply, exported so the hub uses one definition instead of a copy.
func SanitizeNoteTextForDisplay(text string) string { return stripTextControls(text) }

// SanitizeURLValueForDisplay is the same rule for a single-token URL value: an
// entry id and a URL never went through the note collapse, so every control goes.
func SanitizeURLValueForDisplay(text string) string { return stripDisplayControls(text) }

// isNoteControl reports whether r is a control character the whitespace collapse
// cannot consume: C0 apart from the whitespace controls, DEL, and C1 apart from
// the C1 whitespace (NEL), which strings.Fields collapses like any other space.
func isNoteControl(r rune) bool {
	return unicode.IsControl(r) && !unicode.IsSpace(r)
}

// setAgentNote normalizes (keeping lines) and clamps the agent whiteboard and
// publishes the resulting committed notes cut. It is the direct-commit entry
// point; the serialized notes mutators write through stageAgentNote instead,
// because their value is not committed until their metadata save lands.
func (s *Session) setAgentNote(note string) (stored string, changed bool) {
	stored, changed = s.stageAgentNote(note)
	s.publishStandaloneNotesCommit()
	return stored, changed
}

// stageAgentNote is setAgentNote's live-store write alone: no publication, for
// a mutator that owns the commit point and already holds notesUpdateMu.
func (s *Session) stageAgentNote(note string) (stored string, changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ApplyAgentNote(&s.agentNote, note)
}

// addSessionURL validates url plus label, canonicalizes the URL, appends it to
// the session list, and publishes the resulting committed notes cut. It is the
// direct-commit entry point (AddSessionURLForTest and the notes tests); the
// serialized notes mutators stage through stageSessionURLAdd and publish only
// after their metadata save lands.
func (s *Session) addSessionURL(rawURL, label string) (schema.SessionURL, error) {
	entry, err := s.stageSessionURLAdd(rawURL, label)
	if err != nil {
		return schema.SessionURL{}, err
	}
	s.publishStandaloneNotesCommit()
	return entry, nil
}

// stageSessionURLAdd is addSessionURL's live-store write alone: no
// publication, for a mutator that owns the commit point. A re-add of an
// existing canonical URL updates the label and returns the existing entry (id,
// addedBy, addedAt unchanged). It performs no fetch. The mutator persists
// (maybeAutoSave) and emits EventUrlsUpdated after a successful add.
func (s *Session) stageSessionURLAdd(rawURL, label string) (schema.SessionURL, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cwd := ""
	var extraRoots []string
	if s.env != nil {
		cwd = s.env.WorkingDirectory()
		if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
			if scratch := le.SessionScratchDir(); sandbox.SessionScratchDirOwned(scratch) {
				extraRoots = append(extraRoots, scratch)
			}
		}
	}
	if artifactsDir, err := schema.SessionArtifactsDir(s.stateDir, s.id); err == nil {
		extraRoots = append(extraRoots, artifactsDir)
	}
	return ApplySessionURLAdd(&s.sessionURLs, rawURL, label, cwd, extraRoots, s.sclock().Now().UTC().Unix())
}

// removeSessionURL deletes the entry with id, reporting whether one was found,
// and publishes the resulting committed notes cut when one was removed. It is
// the direct-commit entry point; the serialized notes mutators stage through
// stageSessionURLRemove instead.
func (s *Session) removeSessionURL(id string) bool {
	removed := s.stageSessionURLRemove(id)
	if removed {
		s.publishStandaloneNotesCommit()
	}
	return removed
}

// stageSessionURLRemove is removeSessionURL's live-store write alone: no
// publication, for a mutator that owns the commit point and already holds
// notesUpdateMu.
func (s *Session) stageSessionURLRemove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ApplySessionURLRemove(&s.sessionURLs, id)
}

// publishStandaloneNotesCommit publishes the live store after a direct-commit
// write (setAgentNote, addSessionURL, removeSessionURL — the store helpers the
// tests and AddSessionURLForTest call). The serialized notes mutators stage
// their write and hold notesUpdateMu until their metadata save has published,
// so taking the lock here serializes this publish with them and never publishes
// a staged value.
func (s *Session) publishStandaloneNotesCommit() {
	s.notesUpdateMu.Lock()
	defer s.notesUpdateMu.Unlock()
	s.publishCommittedNotesLocked()
}

// canonicalSessionURL resolves raw against cwd (bare paths) and normalizes:
// http(s) lowercases scheme+host, drops default ports, collapses a trailing
// slash on an empty path, and drops the fragment. Bare paths and file:/// URLs
// resolve to file:/// absolute forms checked against the session scope: the
// working directory plus extraRoots, the retained roots (artifacts, scratch)
// the hub's document routes serve beside it. It rejects non-http(s)/file
// schemes and over-length url/label values.
func canonicalSessionURL(raw, cwd string, extraRoots ...string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("urls/add: empty URL")
	}
	// A stored URL is printed by terminals (the TUI details drawer, the notes
	// tool output) and sent to the model, so a control character in the raw
	// input is refused rather than carried: url.Parse rejects ASCII controls but
	// accepts a C1 control, and it keeps one in RawQuery verbatim, which is how
	// a CSI introducer could reach a terminal from a stored link.
	if idx := strings.IndexFunc(trimmed, unicode.IsControl); idx >= 0 {
		control, _ := utf8.DecodeRuneInString(trimmed[idx:])
		return "", fmt.Errorf("urls/add: URL contains the control character %q", control)
	}
	if utf8.RuneCountInString(trimmed) > sessionURLMaxLen {
		return "", fmt.Errorf("urls/add: URL exceeds %d characters", sessionURLMaxLen)
	}
	lowered := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lowered, "http://") || strings.HasPrefix(lowered, "https://"):
		return canonicalHTTPURL(trimmed)
	case strings.HasPrefix(lowered, "file://"):
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return "", fmt.Errorf("urls/add: invalid file URL %q: %w", raw, err)
		}
		if parsed.Host != "" && parsed.Host != "localhost" {
			return "", fmt.Errorf("urls/add: file URL host %q is not supported", parsed.Host)
		}
		// Query and fragment are not path content: without this gate
		// "file:///tmp/foo?bar" and "file:///tmp/foo#frag" would collapse to
		// "file:///tmp/foo", silently dropping the caller's input.
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", fmt.Errorf("urls/add: file URL %q must not carry a query or fragment", raw)
		}
		// Decode URL syntax before the scope check; bare paths stay literal.
		return canonicalFilePath(parsed.Path, cwd, extraRoots, raw)
	default:
		// Any explicit scheme that is not http(s) or file is rejected here,
		// BEFORE the bare-path fallback: inputs like "javascript:alert(1)",
		// "data:text/plain,hi" or "mailto:foo@bar" carry no "://" but must
		// never be stored as file:// entries. A bare path can share the shape
		// ("report:2024.md"), so the error names the "./" form that resolves as
		// a path rather than only the scheme that was read.
		if scheme, _, ok := strings.Cut(trimmed, ":"); ok && isURLScheme(scheme) {
			return "", fmt.Errorf("urls/add: %q is read as the unsupported URL scheme %q; to add a path whose first segment contains a colon, prefix it with ./ (e.g. %q)", trimmed, scheme, "./"+trimmed)
		}
		if strings.Contains(trimmed, "://") {
			scheme, _, _ := strings.Cut(trimmed, "://")
			return "", fmt.Errorf("urls/add: unsupported URL scheme %q", scheme)
		}
		return canonicalFilePath(trimmed, cwd, extraRoots, raw)
	}
}

// isURLScheme reports whether s is a URI scheme per RFC 3986 §3.1
// (ALPHA *( ALPHA / DIGIT / "+" / "-" / "." )): the gate canonicalSessionURL
// uses to tell "this input names a scheme" from "this input is a bare path"
// (a Windows drive letter like "C:" also matches, and is rejected as a
// scheme rather than resolved as a path — this daemon never runs on
// Windows, and a drive-lettered path is meaningless in its scope model).
func isURLScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			continue
		}
		if i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			continue
		}
		return false
	}
	return true
}

// canonicalHTTPURL normalizes an http(s) URL: lowercase scheme+host, drop
// default ports, collapse a trailing slash on an empty path, drop the fragment.
func canonicalHTTPURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("urls/add: invalid URL %q: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("urls/add: unsupported URL scheme %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("urls/add: URL %q has no host", raw)
	}
	// An empty hostname with a non-empty Host (e.g. "http://:80") passes the
	// Host check above but normalizes to an unusable link: Hostname() is what
	// the canonical form is actually built from, so gate on it.
	if parsed.Hostname() == "" {
		return "", fmt.Errorf("urls/add: URL %q has no hostname", raw)
	}
	// Userinfo is never valid here: credentials would be persisted in the
	// URL list, displayed, and used as link href. Reject rather than strip,
	// so a mistyped "user@host" path is not silently rewritten.
	if parsed.User != nil {
		return "", fmt.Errorf("urls/add: URL %q must not contain credentials", raw)
	}
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	switch {
	case port != "":
		parsed.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		// IPv6 literal without a port keeps its brackets; JoinHostPort
		// with an empty port would drop them and emit a malformed host.
		parsed.Host = "[" + host + "]"
	default:
		parsed.Host = host
	}
	parsed.Scheme = scheme
	parsed.Fragment = ""
	// Collapse a trailing slash on an empty path: "https://host/" → "https://host".
	if parsed.EscapedPath() == "/" {
		parsed.Path = ""
		parsed.RawPath = ""
	}
	out := parsed.String()
	if utf8.RuneCountInString(out) > sessionURLMaxLen {
		return "", fmt.Errorf("urls/add: URL exceeds %d characters", sessionURLMaxLen)
	}
	return out, nil
}

// canonicalFilePath resolves a bare path or file-URL path against cwd and
// returns its file:/// absolute form, rejecting paths outside the session's
// served roots. Each root is checked through execenv.RootBoundary, which
// resolves symlinks before the containment comparison; the additional retained
// roots (extraRoots) are boundaries beside the working directory, never a
// widening of it. A path that reaches a root through a symlink alias is
// rebased onto that root's advertised spelling. File-URL callers pass the
// decoded path, so encoded traversal is checked against the scoped hierarchy.
// Bare-path callers pass literal filenames, including any percent signs.
func canonicalFilePath(path, cwd string, extraRoots []string, raw string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("urls/add: empty file path in %q", raw)
	}
	abs := path
	if !filepath.IsAbs(abs) {
		if cwd == "" {
			return "", fmt.Errorf("urls/add: relative path %q has no session working directory", raw)
		}
		abs = filepath.Join(cwd, abs)
	} else if cwd == "" && len(extraRoots) == 0 {
		// No scope to check against: reject an absolute path with no roots
		// fail-closed rather than accepting it unchecked.
		return "", fmt.Errorf("urls/add: absolute path %q has no session working directory", raw)
	}
	abs = filepath.Clean(abs)
	canonicalAbs, err := canonicalScopePath(abs, cwd, extraRoots)
	if err != nil {
		return "", fmt.Errorf("urls/add: path %q %w", raw, err)
	}
	abs = canonicalAbs
	// Serialize through net/url so path delimiters in filenames (#, ?, %)
	// escape instead of parsing back as a fragment, query, or escape:
	// "file://" + abs would let docs/a#b.md round-trip as path docs/a with
	// fragment b.md.
	fileURL := url.URL{Scheme: "file", Path: abs}
	out := fileURL.String()
	if utf8.RuneCountInString(out) > sessionURLMaxLen {
		return "", fmt.Errorf("urls/add: URL exceeds %d characters", sessionURLMaxLen)
	}
	return out, nil
}

var errOutsideSessionScope = errors.New("is outside the session scope")

// canonicalScopePath resolves abs against the session's served roots. A path
// already spelled under one of the roots is kept as given so clients can bind
// it; a path that reaches a root only through a symlink alias is rebased onto
// the accepting root's spelling so the hub's advertised root still contains
// it. The error is execenv.ErrUnresolvedPath when abs does not resolve and
// errOutsideSessionScope when it resolves outside every root; containment runs
// after symlink resolution, so neither a symlink nor a traversal can carry a
// path outside the roots.
func canonicalScopePath(abs, cwd string, extraRoots []string) (string, error) {
	roots := append([]string{cwd}, extraRoots...)
	type acceptingRoot struct {
		root     string
		boundary execenv.RootBoundary
	}
	var accepting []acceptingRoot
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		rb, ok := notesRootBoundary(root)
		if !ok {
			continue
		}
		if _, err := rb.ResolveUnderRoot(abs); errors.Is(err, execenv.ErrUnresolvedPath) {
			return "", execenv.ErrUnresolvedPath
		} else if err != nil {
			continue
		}
		accepting = append(accepting, acceptingRoot{root: root, boundary: rb})
	}
	if len(accepting) == 0 {
		return "", errOutsideSessionScope
	}
	for _, root := range roots {
		if strings.TrimSpace(root) != "" && pathWithinNotesScope(abs, root) {
			return abs, nil
		}
	}
	for _, accepted := range accepting {
		resolved, err := accepted.boundary.ResolveUnderRoot(abs)
		if err != nil {
			continue
		}
		realRoot, err := accepted.boundary.ResolveUnderRoot(filepath.Clean(accepted.root))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return filepath.Join(filepath.Clean(accepted.root), rel), nil
	}
	return "", errOutsideSessionScope
}

// notesRootBoundary returns the RootBoundary view of a local execution
// environment rooted at root, enforcing served-root scope independently of the
// sandbox policy for file tools and command cwd.
func notesRootBoundary(root string) (execenv.RootBoundary, bool) {
	env := execenv.NewLocalExecutionEnvironment(root)
	rb, ok := any(env).(execenv.RootBoundary)
	return rb, ok
}

// pathWithinNotesScope reports whether abs already names root or a descendant
// by its lexical spelling, which a client can bind without resolving symlinks.
func pathWithinNotesScope(abs, root string) bool {
	cleanRoot := filepath.Clean(root)
	if abs == cleanRoot {
		return true
	}
	return strings.HasPrefix(abs, cleanRoot+string(filepath.Separator))
}
