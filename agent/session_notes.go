package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

// ReadCanonicalHumanNote reads committed human-note authority without writing
// or recovering the journal. present distinguishes an explicit clear from a
// snapshot that does not yet own the note. There is no metadata import fallback.
func ReadCanonicalHumanNote(stateDir, sessionID string) (note string, present bool, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return "", false, err
	}
	snapshot, err := mutationstore.Load(afero.NewOsFs(), stateDir, sessionID)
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
	data, err := afero.ReadFile(afero.NewOsFs(), mutationstore.FilePath(stateDir, sessionID))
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
			return runetrim.StripTextControls(*value), true, nil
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

// SanitizeNoteTextForDisplay strips the control characters that must not reach a
// client that renders notes text — the hub's past-session projection, whose
// payload the TUI prints directly. It is the same rule the agent's own load paths
// apply, exported so the hub uses one definition instead of a copy.
func SanitizeNoteTextForDisplay(text string) string { return runetrim.StripTextControls(text) }

// SanitizeURLValueForDisplay is the same rule for a single-token URL value: an
// entry id and a URL never went through the note collapse, so every control goes.
func SanitizeURLValueForDisplay(text string) string { return notes.StripDisplayControls(text) }

// stageAgentNote writes the live store without publishing it. The mutator
// holds notesUpdateMu and commits only after the metadata save succeeds.
func (s *Session) stageAgentNote(note string) (stored string, changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes.StageAgentNote(note)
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
	return s.notes.StageURLAdd(rawURL, label, cwd, extraRoots, s.sclock().Now().UTC().Unix())
}

// stageSessionURLRemove removes the entry from the live store without
// publishing it. The mutator holds notesUpdateMu and owns the commit point.
func (s *Session) stageSessionURLRemove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes.StageURLRemove(id)
}

// publishStandaloneNotesCommit publishes the live store after a direct-commit
// write by AddSessionURLForTest or the notes tests. The serialized mutators stage
// their write and hold notesUpdateMu until their metadata save has published,
// so taking the lock here serializes this publish with them and never publishes
// a staged value.
func (s *Session) publishStandaloneNotesCommit() {
	s.notesUpdateMu.Lock()
	defer s.notesUpdateMu.Unlock()
	s.publishCommittedNotesLocked()
}
