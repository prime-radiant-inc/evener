package hubcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

const (
	transcriptDisplaySnapshotVersion uint64 = 1
	transcriptDisplayStateSubdir            = "transcript-display"
	transcriptDisplayStateFilename          = "state.json"
)

type transcriptDisplaySnapshot struct {
	Version uint64                           `json:"version"`
	Desktop appwire.TranscriptDisplayDefault `json:"desktop"`
	Mobile  appwire.TranscriptDisplayDefault `json:"mobile"`
}

type transcriptDisplayStoreFaults struct {
	BeforeRename func() error
	AfterRename  func() error
}

// TranscriptDisplayPostApplyError wraps a durable failure that happened AFTER
// the rename published the new revision: the stored default advanced, but a
// follow-up directory sync or hook failed. Callers must treat the patch as
// APPLIED - in particular the RPC layer must still broadcast Layout/Applied,
// or every other client stays on the pre-patch revision. Same rule as
// KeybindingsPostRenameError, for the other store.
type TranscriptDisplayPostApplyError struct {
	Err     error
	Layout  appwire.TranscriptViewportClass
	Applied appwire.TranscriptDisplayDefault
}

func (e *TranscriptDisplayPostApplyError) Error() string { return e.Err.Error() }

// Unwrap reports ErrWriteApplied beside the failure itself: this type is the
// transcript-display store's name for that state, so a generic
// errors.Is(err, ErrWriteApplied) check recognizes it too, exactly as
// KeybindingsPostRenameError does.
func (e *TranscriptDisplayPostApplyError) Unwrap() []error { return []error{e.Err, ErrWriteApplied} }

// TranscriptDisplayStore is the hub-authoritative store for the two
// transcript-display defaults. Desktop and Mobile revisions advance
// independently, while one mutex serializes each durable update.
type TranscriptDisplayStore struct {
	mu          sync.Mutex
	fs          afero.Fs
	root        string
	state       transcriptDisplaySnapshot
	loadErr     error
	faults      transcriptDisplayStoreFaults
	onCommitted func(appwire.TranscriptDisplayChangedParams)
}

// NewTranscriptDisplayStore opens the transcript-display state below stateRoot.
// A malformed snapshot returns a usable shipped-default fallback together with
// the load diagnostic; callers must retain both values and report the error.
func NewTranscriptDisplayStore(stateRoot string) (*TranscriptDisplayStore, error) {
	return newTranscriptDisplayStoreFS(afero.NewOsFs(), stateRoot, transcriptDisplayStoreFaults{})
}

// NewTranscriptDisplayStoreForTest is NewTranscriptDisplayStore plus a fault
// hook fired after each rename publishes a patch, so tests outside this
// package can exercise post-apply failure handling
// (TranscriptDisplayPostApplyError).
func NewTranscriptDisplayStoreForTest(stateRoot string, afterRenameFault func() error) (*TranscriptDisplayStore, error) {
	return newTranscriptDisplayStoreFS(afero.NewOsFs(), stateRoot, transcriptDisplayStoreFaults{AfterRename: afterRenameFault})
}

func newTranscriptDisplayStoreFS(fs afero.Fs, stateRoot string, faults transcriptDisplayStoreFaults) (*TranscriptDisplayStore, error) {
	state, err := loadTranscriptDisplaySnapshotFS(fs, stateRoot)
	if err != nil {
		state = transcriptDisplayShippedSnapshot()
	}
	return &TranscriptDisplayStore{
		fs:      fs,
		root:    stateRoot,
		state:   state,
		loadErr: err,
		faults:  faults,
	}, err
}

// Snapshot returns a deep value copy of the canonical Desktop and Mobile
// defaults. The returned custom-content pointer is never shared with the store.
func (s *TranscriptDisplayStore) Snapshot() appwire.TranscriptDisplayDefaults {
	if s == nil {
		return appwire.TranscriptDisplayShippedDefaults()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return transcriptDisplaySnapshotDefaults(s.state)
}

// OnCommitted registers the store's one post-commit sink. It runs after a
// patch actually advanced a layout's published revision, with the new
// canonical value, including the post-apply-failure case where the state
// applied but a follow-up durable step failed. The callback runs after the
// store unlocks, so it may broadcast. A handler cannot bypass it: the only
// way to advance a layout is Patch.
func (s *TranscriptDisplayStore) OnCommitted(fn func(appwire.TranscriptDisplayChangedParams)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onCommitted = fn
}

// Patch validates and durably updates one layout using optimistic revision
// checking. A durable error before rename leaves the old state published; an
// error after rename publishes the new canonical state in memory.
func (s *TranscriptDisplayStore) Patch(params appwire.TranscriptDisplayDefaultsPatchParams) (appwire.TranscriptDisplayPatchResponse, error) {
	if s == nil {
		return appwire.TranscriptDisplayPatchResponse{}, errors.New("transcript display store is not configured")
	}
	if !validTranscriptDisplayLayout(params.Layout) {
		return appwire.TranscriptDisplayPatchResponse{}, fmt.Errorf("invalid transcript display viewport class %q", params.Layout)
	}
	if err := appwire.ValidateTranscriptDisplayConfig(params.Config); err != nil {
		return appwire.TranscriptDisplayPatchResponse{}, err
	}

	s.mu.Lock()
	var (
		committed   bool
		changed     appwire.TranscriptDisplayChangedParams
		onCommitted = s.onCommitted
	)
	defer func() {
		s.mu.Unlock()
		if committed && onCommitted != nil {
			onCommitted(changed)
		}
	}()
	if s.loadErr != nil {
		return appwire.TranscriptDisplayPatchResponse{}, fmt.Errorf("transcript display state is unavailable: %w", s.loadErr)
	}

	current := transcriptDisplaySnapshotLayout(s.state, params.Layout)
	if current.Revision != params.ExpectedRevision {
		return appwire.TranscriptDisplayPatchResponse{}, transcriptDisplayConflict(params.Layout, current, params.ExpectedRevision)
	}
	if reflect.DeepEqual(current.Config, params.Config) {
		return transcriptDisplayPatchResponse(params.Layout, current), nil
	}
	if current.Revision == math.MaxUint64 {
		return appwire.TranscriptDisplayPatchResponse{}, fmt.Errorf("transcript display %s revision overflow", params.Layout)
	}

	next := cloneTranscriptDisplaySnapshot(s.state)
	updated := transcriptDisplaySnapshotLayoutPtr(&next, params.Layout)
	updated.Revision++
	updated.Config = cloneTranscriptDisplayConfig(params.Config)
	renamed, err := saveTranscriptDisplaySnapshotFS(s.fs, s.root, next, s.faults)
	if renamed {
		s.state = next
		committed = true
		changed = appwire.TranscriptDisplayChangedParams(transcriptDisplayPatchResponse(params.Layout, *updated))
	}
	if err != nil {
		if renamed {
			return appwire.TranscriptDisplayPatchResponse{}, &TranscriptDisplayPostApplyError{
				Err:     err,
				Layout:  params.Layout,
				Applied: cloneTranscriptDisplayDefault(*updated),
			}
		}
		return appwire.TranscriptDisplayPatchResponse{}, err
	}
	return transcriptDisplayPatchResponse(params.Layout, *updated), nil
}

func validTranscriptDisplayLayout(layout appwire.TranscriptViewportClass) bool {
	switch layout {
	case appwire.TranscriptViewportDesktop, appwire.TranscriptViewportMobile:
		return true
	default:
		return false
	}
}

func transcriptDisplayConflict(layout appwire.TranscriptViewportClass, current appwire.TranscriptDisplayDefault, expected uint64) appwire.WireError {
	return appwire.WireError{
		Code:    appwire.CodeConflict,
		Message: fmt.Sprintf("transcript display %s revision conflict: expected %d, current %d", layout, expected, current.Revision),
		Data: appwire.TranscriptDisplayConflictData{
			EvenerErrorInfo: appwire.ErrorConflict,
			Layout:          layout,
			Current:         cloneTranscriptDisplayDefault(current),
		},
	}
}

func transcriptDisplayPatchResponse(layout appwire.TranscriptViewportClass, current appwire.TranscriptDisplayDefault) appwire.TranscriptDisplayPatchResponse {
	return appwire.TranscriptDisplayPatchResponse{
		Layout:   layout,
		Revision: current.Revision,
		Config:   cloneTranscriptDisplayConfig(current.Config),
	}
}

func transcriptDisplaySnapshotLayout(state transcriptDisplaySnapshot, layout appwire.TranscriptViewportClass) appwire.TranscriptDisplayDefault {
	if layout == appwire.TranscriptViewportMobile {
		return cloneTranscriptDisplayDefault(state.Mobile)
	}
	return cloneTranscriptDisplayDefault(state.Desktop)
}

func transcriptDisplaySnapshotLayoutPtr(state *transcriptDisplaySnapshot, layout appwire.TranscriptViewportClass) *appwire.TranscriptDisplayDefault {
	if layout == appwire.TranscriptViewportMobile {
		return &state.Mobile
	}
	return &state.Desktop
}

func transcriptDisplayStatePath(stateRoot string) string {
	return filepath.Join(stateRoot, transcriptDisplayStateSubdir, transcriptDisplayStateFilename)
}

func loadTranscriptDisplaySnapshotFS(fs afero.Fs, stateRoot string) (transcriptDisplaySnapshot, error) {
	empty := transcriptDisplayShippedSnapshot()
	if stateRoot == "" {
		return empty, nil
	}
	data, ok, err := readStateFile(fs, transcriptDisplayStatePath(stateRoot), "transcript display")
	if err != nil {
		return empty, err
	}
	if !ok || len(bytes.TrimSpace(data)) == 0 {
		return empty, nil
	}

	var state transcriptDisplaySnapshot
	if err := decodeStateFileStrict(data, "transcript display", &state); err != nil {
		return empty, err
	}
	thinkingOpenPresent, err := validateTranscriptDisplaySnapshotShape(data)
	if err != nil {
		return empty, fmt.Errorf("validate transcript display state shape: %w", err)
	}
	if err := validateTranscriptDisplaySnapshot(state); err != nil {
		return empty, fmt.Errorf("validate transcript display state: %w", err)
	}
	for _, layout := range []appwire.TranscriptViewportClass{appwire.TranscriptViewportDesktop, appwire.TranscriptViewportMobile} {
		def := transcriptDisplaySnapshotLayoutPtr(&state, layout)
		appwire.ApplyTranscriptDisplayThinkingOpenFixup(def.Config.Content.Custom, thinkingOpenPresent[layout])
	}
	return state, nil
}

func saveTranscriptDisplaySnapshotFS(fs afero.Fs, stateRoot string, state transcriptDisplaySnapshot, faults transcriptDisplayStoreFaults) (renamed bool, err error) {
	if err := validateTranscriptDisplaySnapshot(state); err != nil {
		return false, err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return false, fmt.Errorf("marshal transcript display state: %w", err)
	}
	if stateRoot == "" {
		return true, nil
	}
	return writeStateFileAtomic(fs, transcriptDisplayStatePath(stateRoot), stateRoot, "transcript display", data, faults.BeforeRename, faults.AfterRename)
}

func validateTranscriptDisplaySnapshot(state transcriptDisplaySnapshot) error {
	if state.Version != transcriptDisplaySnapshotVersion {
		return fmt.Errorf("unsupported transcript display state version %d", state.Version)
	}
	if err := appwire.ValidateTranscriptDisplayConfig(state.Desktop.Config); err != nil {
		return fmt.Errorf("desktop config: %w", err)
	}
	if err := appwire.ValidateTranscriptDisplayConfig(state.Mobile.Config); err != nil {
		return fmt.Errorf("mobile config: %w", err)
	}
	return nil
}

// validateTranscriptDisplaySnapshotShape checks the stored shape and reports,
// per layout, whether the custom vector carried thinkingOpenByDefault - the
// one fact the legacy fixup needs that the canonical struct cannot express.
func validateTranscriptDisplaySnapshotShape(raw []byte) (map[appwire.TranscriptViewportClass]bool, error) {
	thinkingOpenPresent := map[appwire.TranscriptViewportClass]bool{}
	top, err := transcriptDisplaySnapshotObjectFields(raw)
	if err != nil {
		return nil, err
	}
	if err := requireTranscriptDisplaySnapshotFields(top, "version", "desktop", "mobile"); err != nil {
		return nil, err
	}
	for _, layout := range []string{"desktop", "mobile"} {
		present, err := validateTranscriptDisplaySnapshotDefaultShape(layout, top[layout])
		if err != nil {
			return nil, err
		}
		thinkingOpenPresent[appwire.TranscriptViewportClass(layout)] = present
	}
	return thinkingOpenPresent, nil
}

func validateTranscriptDisplaySnapshotDefaultShape(layout string, raw json.RawMessage) (bool, error) {
	fields, err := transcriptDisplaySnapshotObjectFields(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %w", layout, err)
	}
	if err := requireTranscriptDisplaySnapshotFields(fields, "revision", "config"); err != nil {
		return false, fmt.Errorf("%s: %w", layout, err)
	}
	if bytes.Equal(bytes.TrimSpace(fields["revision"]), []byte("null")) {
		return false, fmt.Errorf("%s revision must be an unsigned integer", layout)
	}
	configFields, err := transcriptDisplaySnapshotObjectFields(fields["config"])
	if err != nil {
		return false, fmt.Errorf("%s config: %w", layout, err)
	}
	if err := requireTranscriptDisplaySnapshotFields(configFields, "version", "content", "advanced"); err != nil {
		return false, fmt.Errorf("%s config: %w", layout, err)
	}
	advancedFields, err := transcriptDisplaySnapshotObjectFields(configFields["advanced"])
	if err != nil {
		return false, fmt.Errorf("%s advanced: %w", layout, err)
	}
	if err := requireTranscriptDisplaySnapshotFields(advancedFields, "roundTimings", "tokenCounts", "estimatedCost", "systemEvents", "promptEvents", "hookExits"); err != nil {
		return false, fmt.Errorf("%s advanced: %w", layout, err)
	}
	if err := requireTranscriptDisplaySnapshotBooleans(advancedFields, "roundTimings", "tokenCounts", "estimatedCost", "systemEvents", "promptEvents"); err != nil {
		return false, fmt.Errorf("%s advanced: %w", layout, err)
	}

	contentFields, err := transcriptDisplaySnapshotObjectFields(configFields["content"])
	if err != nil {
		return false, fmt.Errorf("%s content: %w", layout, err)
	}
	if err := requireTranscriptDisplaySnapshotFields(contentFields, "kind"); err != nil {
		return false, fmt.Errorf("%s content: %w", layout, err)
	}
	var kind appwire.TranscriptContentKind
	if err := json.Unmarshal(contentFields["kind"], &kind); err != nil {
		return false, fmt.Errorf("%s content kind: %w", layout, err)
	}
	switch kind {
	case appwire.TranscriptContentKindPreset:
		if err := requireTranscriptDisplaySnapshotFields(contentFields, "level"); err != nil {
			return false, fmt.Errorf("%s content: %w", layout, err)
		}
		if _, ok := contentFields["custom"]; ok {
			return false, fmt.Errorf("%s content cannot contain both preset and custom representations", layout)
		}
	case appwire.TranscriptContentKindCustom:
		if err := requireTranscriptDisplaySnapshotFields(contentFields, "custom"); err != nil {
			return false, fmt.Errorf("%s content: %w", layout, err)
		}
		if _, ok := contentFields["level"]; ok {
			return false, fmt.Errorf("%s content cannot contain both custom and preset representations", layout)
		}
		customFields, err := transcriptDisplaySnapshotObjectFields(contentFields["custom"])
		if err != nil {
			return false, fmt.Errorf("%s custom: %w", layout, err)
		}
		if err := requireTranscriptDisplaySnapshotFields(customFields, "toolIntent", "toolCalls", "reasoning", "expandByDefault"); err != nil {
			return false, fmt.Errorf("%s custom: %w", layout, err)
		}
		if err := requireTranscriptDisplaySnapshotBooleans(customFields, "toolIntent", "toolCalls", "reasoning", "expandByDefault"); err != nil {
			return false, fmt.Errorf("%s custom: %w", layout, err)
		}
		// thinkingOpenByDefault is optional in a stored custom vector (see
		// fixupTranscriptDisplaySnapshotThinkingOpen); when present it must
		// be a literal boolean, which strict decoding alone does not enforce
		// for null.
		if _, ok := customFields["thinkingOpenByDefault"]; ok {
			if err := requireTranscriptDisplaySnapshotBooleans(customFields, "thinkingOpenByDefault"); err != nil {
				return false, fmt.Errorf("%s custom: %w", layout, err)
			}
			return true, nil
		}
	default:
		// Semantic validation reports the canonical invalid-kind error.
	}
	return false, nil
}

func transcriptDisplaySnapshotObjectFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("expected JSON object")
	}
	return fields, nil
}

func requireTranscriptDisplaySnapshotFields(fields map[string]json.RawMessage, names ...string) error {
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("missing required field %q", name)
		}
	}
	return nil
}

func requireTranscriptDisplaySnapshotBooleans(fields map[string]json.RawMessage, names ...string) error {
	for _, name := range names {
		value := bytes.TrimSpace(fields[name])
		if !bytes.Equal(value, []byte("true")) && !bytes.Equal(value, []byte("false")) {
			return fmt.Errorf("field %q must be a boolean", name)
		}
	}
	return nil
}

func transcriptDisplayShippedSnapshot() transcriptDisplaySnapshot {
	defaults := appwire.TranscriptDisplayShippedDefaults()
	return transcriptDisplaySnapshot{
		Version: transcriptDisplaySnapshotVersion,
		Desktop: cloneTranscriptDisplayDefault(defaults.Desktop),
		Mobile:  cloneTranscriptDisplayDefault(defaults.Mobile),
	}
}

func transcriptDisplaySnapshotDefaults(state transcriptDisplaySnapshot) appwire.TranscriptDisplayDefaults {
	return appwire.TranscriptDisplayDefaults{
		Desktop: cloneTranscriptDisplayDefault(state.Desktop),
		Mobile:  cloneTranscriptDisplayDefault(state.Mobile),
	}
}

func cloneTranscriptDisplaySnapshot(state transcriptDisplaySnapshot) transcriptDisplaySnapshot {
	return transcriptDisplaySnapshot{
		Version: state.Version,
		Desktop: cloneTranscriptDisplayDefault(state.Desktop),
		Mobile:  cloneTranscriptDisplayDefault(state.Mobile),
	}
}

func cloneTranscriptDisplayDefault(value appwire.TranscriptDisplayDefault) appwire.TranscriptDisplayDefault {
	value.Config = cloneTranscriptDisplayConfig(value.Config)
	return value
}

func cloneTranscriptDisplayConfig(value appwire.TranscriptDisplayConfig) appwire.TranscriptDisplayConfig {
	if value.Content.Custom != nil {
		custom := *value.Content.Custom
		value.Content.Custom = &custom
	}
	return value
}
