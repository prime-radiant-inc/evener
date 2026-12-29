package transcriptview

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// transcriptExpansionJSONL returns the exact persisted JSONL lines for a
// pinned turn span.
func transcriptExpansionJSONL(data Data, pin int) ([]byte, error) {
	if pin < 0 || pin >= len(data.Entries) {
		return nil, fmt.Errorf("invalid_request: expand_turn %d does not identify a transcript turn", pin)
	}
	if !data.Entries[pin].Turn.InPublicTranscript() {
		return nil, fmt.Errorf("invalid_request: expand_turn %d does not identify a public transcript turn", pin)
	}
	if len(data.EntryLines) != len(data.Entries) {
		return nil, errors.New("transcript expansion unavailable: persisted entries are not retained")
	}

	first, last, ok := resolvePinnedSpan(data.Entries, pin)
	if !ok {
		return nil, fmt.Errorf("invalid_request: expand_turn %d does not identify a transcript turn", pin)
	}
	exact := make([]byte, 0)
	for _, line := range data.EntryLines[first : last+1] {
		exact = append(exact, line...)
		exact = append(exact, '\n')
	}
	return exact, nil
}

// publicTranscriptEntry strips correlation metadata that is durable only for
// crash recovery, and omits the kinds TurnKind.PublicTranscript excludes.
func publicTranscriptEntry(entry transcript.Entry) (transcript.Entry, bool) {
	if !entry.Turn.InPublicTranscript() {
		return transcript.Entry{}, false
	}
	entry.Turn.AttentionID = ""
	entry.Turn.AttentionResolution = nil
	entry.Turn.DelegateDeliveryCommits = nil
	var content []llm.ContentPart
	for i, part := range entry.Turn.Message.Content {
		if part.SchemaDisclosureKeys != nil {
			if content == nil {
				content = append([]llm.ContentPart(nil), entry.Turn.Message.Content...)
			}
			content[i].SchemaDisclosureKeys = nil
		}
	}
	if content != nil {
		entry.Turn.Message.Content = content
	}
	return entry, true
}

// PublicTranscriptEntries returns the public projection of entries.
func PublicTranscriptEntries(entries []transcript.Entry) []transcript.Entry {
	public := make([]transcript.Entry, 0, len(entries))
	for _, entry := range entries {
		entry, include := publicTranscriptEntry(entry)
		if !include {
			continue
		}
		entry.Seq = len(public)
		public = append(public, entry)
	}
	return public
}

func publicTranscriptData(data Data) Data {
	public := Data{Header: data.Header, Skipped: data.Skipped}
	retainLines := len(data.EntryLines) == len(data.Entries)
	public.Entries = make([]transcript.Entry, 0, len(data.Entries))
	if retainLines {
		public.EntryLines = make([][]byte, 0, len(data.EntryLines))
	}
	for i, entry := range data.Entries {
		entry, include := publicTranscriptEntry(entry)
		if !include {
			continue
		}
		entry.Seq = len(public.Entries)
		public.Entries = append(public.Entries, entry)
		if retainLines {
			line, include, err := publicTranscriptLine(data.EntryLines[i], entry.Seq, data.Entries[i].Turn)
			if err != nil || !include {
				// The retained line was strictly decoded into entry above, and its
				// turn already passed the same inclusion check.
				panic("validated transcript entry could not be projected publicly")
			}
			public.EntryLines = append(public.EntryLines, line)
		}
	}
	return public
}

// publicTranscriptLine projects one retained entry line for the public view,
// renumbering seq to the public position seq and redacting the private
// correlation keys.
//
// turn is the same line as the caller's strict decode produced, and it alone
// decides whether the entry holds a public position. Reading that decision off
// the raw bytes would be a second definition of it: encoding/json matches field
// names case-insensitively, so a line carrying both original_ordinal and
// ORIGINAL_ORDINAL decodes to one answer while a map lookup of the exact key
// gives another, and the range a caller counts would disagree with the lines
// this returns. The raw maps are used only for what needs the bytes:
// redaction, seq rewriting, and keeping every other field as written.
//
// original_ordinal is the exception: the caller has already established the
// turn is public, so no spelling of that key may survive into the emitted line.
// Marshaling the map sorts keys, and decoding takes the last occurrence, so a
// source line carrying both spellings would emit the uppercase one first and
// re-decode as a fold copy — a consumer of this JSONL would drop the turn the
// range just selected, while the markdown path shows it.
func publicTranscriptLine(line []byte, seq int, turn schema.Turn) ([]byte, bool, error) {
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(line, &entry); err != nil {
		return nil, false, fmt.Errorf("decode public transcript entry: %w", err)
	}
	var rawTurn map[string]json.RawMessage
	if err := json.Unmarshal(entry["turn"], &rawTurn); err != nil {
		return nil, false, fmt.Errorf("decode public transcript turn: %w", err)
	}
	if !turn.InPublicTranscript() {
		return nil, false, nil
	}
	delete(rawTurn, "attention_id")
	delete(rawTurn, "attention_resolution")
	delete(rawTurn, "delegate_delivery_commits")
	stripPublicSchemaKeys(rawTurn, turn.Message.Content)
	dropJSONFieldSpellings(rawTurn, "original_ordinal")
	encodedTurn, err := json.Marshal(rawTurn)
	if err != nil {
		return nil, false, fmt.Errorf("encode public transcript turn: %w", err)
	}
	entry["turn"] = encodedTurn
	entry["seq"], err = json.Marshal(seq)
	if err != nil {
		return nil, false, fmt.Errorf("encode public transcript sequence: %w", err)
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return nil, false, fmt.Errorf("encode public transcript entry: %w", err)
	}
	return encoded, true, nil
}

func stripPublicSchemaKeys(rawTurn map[string]json.RawMessage, parts []llm.ContentPart) {
	if !slices.ContainsFunc(parts, func(p llm.ContentPart) bool { return p.SchemaDisclosureKeys != nil }) {
		return
	}
	var message map[string]json.RawMessage
	if json.Unmarshal(rawTurn["message"], &message) != nil {
		return
	}
	var content []json.RawMessage
	if json.Unmarshal(message["content"], &content) != nil {
		return
	}
	for i := range content {
		var part map[string]json.RawMessage
		if json.Unmarshal(content[i], &part) != nil {
			return
		}
		if dropJSONFieldSpellings(part, "schema_disclosure_keys") {
			content[i], _ = json.Marshal(part)
		}
	}
	message["content"], _ = json.Marshal(content)
	rawTurn["message"], _ = json.Marshal(message)
}

// encoding/json accepts any casing of a field name, so public redaction must too.
func dropJSONFieldSpellings(m map[string]json.RawMessage, field string) bool {
	before := len(m)
	for key := range m {
		if strings.EqualFold(key, field) {
			delete(m, key)
		}
	}
	return len(m) != before
}
