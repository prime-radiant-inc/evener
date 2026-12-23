package hubcore

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

// SpeechSelection persists user intent only. Availability and the wire model
// depend on the provider registry at the time of a request.
type SpeechSelection struct {
	Revision uint64 `json:"revision"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type SpeechStore struct {
	mu        sync.Mutex
	root      string
	selection SpeechSelection
	Changed   CommitHook[SpeechSelection]
}

func NewSpeechStore(root string) (*SpeechStore, error) {
	store := &SpeechStore{root: root}
	raw, ok, err := readStateFile(afero.NewOsFs(), store.path(), "speech")
	if err != nil {
		return nil, err
	}
	if ok {
		if err := decodeStateFileStrict(raw, "speech", &store.selection); err != nil {
			return nil, err
		}
		s := store.selection
		if s.Revision == 0 || (s.Provider == "") != (s.Model == "") {
			return nil, errors.New("invalid persisted speech selection")
		}
	}
	return store, nil
}

func (s *SpeechStore) path() string {
	return filepath.Join(s.root, "speech.json")
}

func (s *SpeechStore) Snapshot() SpeechSelection {
	if s == nil {
		return SpeechSelection{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selection
}

// Set serializes writes and broadcasts in revision order. A published rename
// is visible even if the subsequent directory sync failed.
func (s *SpeechStore) Set(params appwire.SpeechSettingsSetParams) (SpeechSelection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.selection
	if old.Revision != params.ExpectedRevision {
		return old, appwire.Conflict("Dictation settings changed. Reload before saving.")
	}
	if params.Provider == old.Provider && params.Model == old.Model {
		return old, nil
	}
	if old.Revision >= 1<<53-1 {
		return old, errors.New("speech settings revision exhausted")
	}
	next := SpeechSelection{Revision: old.Revision + 1, Provider: params.Provider, Model: params.Model}
	data, err := json.Marshal(next)
	if err != nil {
		return old, err
	}
	renamed, err := writeStateFileAtomic(afero.NewOsFs(), s.path(), s.root, "speech", data, nil, nil)
	if renamed {
		s.selection = next
		s.Changed.EmitCommitted(next)
	}
	return s.selection, err
}
