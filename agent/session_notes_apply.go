package agent

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// Headless shared-notes writes: the rules the live Session and the ACP meta
// surface apply to a whiteboard or URL list, without a Session or a journal.
// Callers own serialization (Session.mu, acpbridge.Store.UpdateMeta) and the
// persistence that follows.

// ApplyAgentNote normalizes note with the whiteboard rule and stores it in
// target, reporting the stored value and whether it changed.
func ApplyAgentNote(target *string, note string) (stored string, changed bool) {
	normalized := normalizeWhiteboard(note)
	if *target == normalized {
		return *target, false
	}
	*target = normalized
	return normalized, true
}

// ApplySessionURLAdd validates rawURL and label, canonicalizes the URL against
// cwd and the session's additional served roots (its retained artifacts and
// scratch directories), and appends the entry to urls with a fresh id, addedBy
// "agent" and addedAt. A re-add of an existing canonical URL updates that
// entry's label and returns it with its id, addedBy and addedAt unchanged. A
// file link, new or re-added, must name a readable regular file.
//
// The list is replaced rather than edited in place: a caller that holds a
// shallow copy of the list (acpbridge.Store.UpdateMeta compares the loaded
// meta to its mutated copy) would otherwise see its own in-place edit in both
// sides and skip the save.
func ApplySessionURLAdd(urls *[]schema.SessionURL, rawURL, label, cwd string, extraRoots []string, addedAt int64) (schema.SessionURL, error) {
	canonical, err := canonicalSessionURL(rawURL, cwd, extraRoots...)
	if err != nil {
		return schema.SessionURL{}, err
	}
	if err := checkFileLinkTarget(canonical); err != nil {
		return schema.SessionURL{}, err
	}
	clampedLabel := normalizeLabel(label)
	if utf8.RuneCountInString(clampedLabel) > sessionLabelMaxLen {
		return schema.SessionURL{}, fmt.Errorf("urls/add: label exceeds %d characters", sessionLabelMaxLen)
	}
	entries := append([]schema.SessionURL(nil), (*urls)...)
	for i := range entries {
		if entries[i].URL == canonical {
			entries[i].Label = clampedLabel
			*urls = entries
			return entries[i], nil
		}
	}
	if len(entries) >= sessionURLMax {
		return schema.SessionURL{}, fmt.Errorf("urls/add: session URL list is full (%d entries)", sessionURLMax)
	}
	id, err := identifier.NewClientMutationID()
	if err != nil {
		return schema.SessionURL{}, fmt.Errorf("urls/add: mint entry id: %w", err)
	}
	entry := schema.SessionURL{
		ID:      id,
		URL:     canonical,
		Label:   clampedLabel,
		AddedBy: "agent",
		AddedAt: addedAt,
	}
	entries = append(entries, entry)
	*urls = entries
	return entry, nil
}

// checkFileLinkTarget rejects a canonical file:/// link the document pane could
// not open: one naming a missing path, a directory or other non-regular file,
// or a file this process cannot read. Other schemes pass unchecked.
func checkFileLinkTarget(canonical string) error {
	parsed, err := url.Parse(canonical)
	if err != nil {
		return fmt.Errorf("urls/add: invalid URL %q: %w", canonical, err)
	}
	if parsed.Scheme != "file" {
		return nil
	}
	target, err := filepath.EvalSymlinks(parsed.Path)
	if err != nil {
		return fmt.Errorf("urls/add: cannot link to file: %w", err)
	}
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		return fmt.Errorf("urls/add: %q is a directory; link to a file inside it", parsed.Path)
	}
	// Never blocks, even if a FIFO takes the file's place after the checks above.
	file, err := identifier.OpenRegularNoFollow(target)
	if err != nil {
		return fmt.Errorf("urls/add: cannot link to file: %w", err)
	}
	return file.Close()
}

// ApplySessionURLRemove deletes the entry with id from urls, reporting whether
// one was found. It replaces the list rather than shifting it in place, for the
// reason ApplySessionURLAdd documents.
func ApplySessionURLRemove(urls *[]schema.SessionURL, id string) bool {
	entries := *urls
	for i := range entries {
		if entries[i].ID == id {
			remaining := append([]schema.SessionURL(nil), entries[:i]...)
			remaining = append(remaining, entries[i+1:]...)
			*urls = remaining
			return true
		}
	}
	return false
}
