package agent

import (
	"os"
	"sync"
)

// shellEvidenceMemo keeps the runtime-loss evidence last read from each shell
// journal. Every pass of every stop needs the whole tree's shell evidence, and
// closing a tree stops each root delegate in turn, so without it a close decodes
// every journal once per root.
//
// An entry stands for one exact file. Shell journals are append-only, so any
// write moves the size, and a replaced file is a different file: either one
// misses. Failed reads are never kept. The zero value is ready to use, and
// the evidence it returns is shared, so callers only read it.
type shellEvidenceMemo struct {
	mu      sync.Mutex
	entries map[string]shellEvidenceEntry
}

type shellEvidenceEntry struct {
	journal  os.FileInfo
	evidence shellRuntimeLossEvidence
}

// read returns path's evidence, decoding the journal only when it is not the
// file the kept evidence came from. A nil memo always decodes.
func (m *shellEvidenceMemo) read(path string) (shellRuntimeLossEvidence, error) {
	if m == nil {
		return collectShellRuntimeLossEvidence(path)
	}
	// Sampled before the read: an append racing the read leaves the entry
	// describing a shorter file, which the next call misses on.
	journal, statErr := os.Stat(path)
	if statErr == nil {
		m.mu.Lock()
		entry, known := m.entries[path]
		m.mu.Unlock()
		if known && sameJournalContent(entry.journal, journal) {
			return entry.evidence, nil
		}
	}
	evidence, err := collectShellRuntimeLossEvidence(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil || statErr != nil {
		delete(m.entries, path)
		return evidence, err
	}
	if m.entries == nil {
		m.entries = make(map[string]shellEvidenceEntry)
	}
	m.entries[path] = shellEvidenceEntry{journal: journal, evidence: evidence}
	return evidence, nil
}

func sameJournalContent(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
