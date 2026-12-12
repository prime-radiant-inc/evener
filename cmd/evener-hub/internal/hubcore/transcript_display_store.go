package hubcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"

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
// independently, while one mutex serializes each durable update; the
// revisioned-store spine owns that ceremony, and the policies below name
// this store's decisions.
type TranscriptDisplayStore struct {
	store *revisionedStore[transcriptDisplaySnapshot, appwire.TranscriptDisplayChangedParams]
}

// NewTranscriptDisplayStore opens the transcript-display state below stateRoot.
// A malformed snapshot returns a usable shipped-default fallback together with
// the load diagnostic; callers must retain both values and report the error.
func NewTranscriptDisplayStore(stateRoot string) (*TranscriptDisplayStore, error) {
	return newTranscriptDisplayStoreFS(afero.NewOsFs(), stateRoot, storeFaults{})
}

// NewTranscriptDisplayStoreForTest is NewTranscriptDisplayStore plus a fault
// hook fired after each rename publishes a patch, so tests outside this
// package can exercise post-apply failure handling
// (TranscriptDisplayPostApplyError).
func NewTranscriptDisplayStoreForTest(stateRoot string, afterRenameFault func() error) (*TranscriptDisplayStore, error) {
	return newTranscriptDisplayStoreFS(afero.NewOsFs(), stateRoot, storeFaults{AfterRename: afterRenameFault})
}

func newTranscriptDisplayStoreFS(fs afero.Fs, stateRoot string, faults storeFaults) (*TranscriptDisplayStore, error) {
	opened, err := openRevisionedStore[transcriptDisplaySnapshot, appwire.TranscriptDisplayChangedParams](fs, stateRoot, faults, loadTranscriptDisplaySnapshotFS, transcriptDisplayShippedSnapshot)
	return &TranscriptDisplayStore{store: opened}, err
}

// Snapshot returns a deep value copy of the canonical Desktop and Mobile
// defaults. The returned custom-content pointer is never shared with the store.
func (s *TranscriptDisplayStore) Snapshot() appwire.TranscriptDisplayDefaults {
	if s == nil {
		return appwire.TranscriptDisplayShippedDefaults()
	}
	return revisionedView(s.store, transcriptDisplaySnapshotDefaults)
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
	s.store.onCommitted(fn)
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
	return patchRevisioned(s.store, transcriptDisplayPatchPolicies, params.Layout, params.Config, params.ExpectedRevision)
}

// transcriptDisplayPatchPolicies is the transcript-display store's declaration
// on the revisioned-store spine: one revision per layout (the key), a patch's
// response names its layout, the sink hears that same response as the changed
// value, and the post-apply error carries the layout and the applied default
// so the handler reconciles the requesting client from the error itself.
var transcriptDisplayPatchPolicies = revisionedPolicies[transcriptDisplaySnapshot, appwire.TranscriptViewportClass, appwire.TranscriptDisplayConfig, appwire.TranscriptDisplayPatchResponse, appwire.TranscriptDisplayChangedParams]{
	Unavailable: func(loadErr error) error {
		return fmt.Errorf("transcript display state is unavailable: %w", loadErr)
	},
	Revision: func(state transcriptDisplaySnapshot, layout appwire.TranscriptViewportClass) uint64 {
		return transcriptDisplaySnapshotLayoutPtr(&state, layout).Revision
	},
	Conflict: func(state transcriptDisplaySnapshot, layout appwire.TranscriptViewportClass, expected uint64) appwire.WireError {
		return transcriptDisplayConflict(layout, transcriptDisplaySnapshotLayout(state, layout), expected)
	},
	Unchanged: func(state transcriptDisplaySnapshot, layout appwire.TranscriptViewportClass, config appwire.TranscriptDisplayConfig) (appwire.TranscriptDisplayPatchResponse, bool) {
		current := transcriptDisplaySnapshotLayout(state, layout)
		if !reflect.DeepEqual(current.Config, config) {
			return appwire.TranscriptDisplayPatchResponse{}, false
		}
		return transcriptDisplayPatchResponse(layout, current), true
	},
	Overflow: func(layout appwire.TranscriptViewportClass) error {
		return fmt.Errorf("transcript display %s revision overflow", layout)
	},
	Next: func(state transcriptDisplaySnapshot, layout appwire.TranscriptViewportClass, config appwire.TranscriptDisplayConfig) (transcriptDisplaySnapshot, appwire.TranscriptDisplayPatchResponse) {
		next := cloneTranscriptDisplaySnapshot(state)
		updated := transcriptDisplaySnapshotLayoutPtr(&next, layout)
		updated.Revision++
		updated.Config = cloneTranscriptDisplayConfig(config)
		return next, transcriptDisplayPatchResponse(layout, *updated)
	},
	Changed: func(result appwire.TranscriptDisplayPatchResponse) appwire.TranscriptDisplayChangedParams {
		return appwire.TranscriptDisplayChangedParams(result)
	},
	Save: saveTranscriptDisplaySnapshotFS,
	PostRename: func(err error, next transcriptDisplaySnapshot, layout appwire.TranscriptViewportClass) error {
		return &TranscriptDisplayPostApplyError{
			Err:     err,
			Layout:  layout,
			Applied: cloneTranscriptDisplayDefault(*transcriptDisplaySnapshotLayoutPtr(&next, layout)),
		}
	},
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
	return loadRevisionedSnapshot(fs, stateRoot, "transcript display", transcriptDisplayStatePath, transcriptDisplayShippedSnapshot, validateLoadedTranscriptDisplaySnapshot)
}

func validateLoadedTranscriptDisplaySnapshot(raw []byte, state *transcriptDisplaySnapshot) error {
	thinkingOpenPresent, err := validateTranscriptDisplaySnapshotShape(raw)
	if err != nil {
		return fmt.Errorf("validate transcript display state shape: %w", err)
	}
	if err := validateTranscriptDisplaySnapshot(*state); err != nil {
		return fmt.Errorf("validate transcript display state: %w", err)
	}
	for _, layout := range []appwire.TranscriptViewportClass{appwire.TranscriptViewportDesktop, appwire.TranscriptViewportMobile} {
		def := transcriptDisplaySnapshotLayoutPtr(state, layout)
		appwire.ApplyTranscriptDisplayThinkingOpenFixup(def.Config.Content.Custom, thinkingOpenPresent[layout])
	}
	return nil
}

func saveTranscriptDisplaySnapshotFS(fs afero.Fs, stateRoot string, state transcriptDisplaySnapshot, faults storeFaults) (renamed bool, err error) {
	return saveRevisionedSnapshot(fs, stateRoot, "transcript display", transcriptDisplayStatePath, state, validateTranscriptDisplaySnapshot, faults)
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
	top, err := snapshotObjectFields(raw)
	if err != nil {
		return nil, err
	}
	if err := requireSnapshotFields(top, "version", "desktop", "mobile"); err != nil {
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
	fields, err := snapshotObjectFields(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %w", layout, err)
	}
	if err := requireSnapshotFields(fields, "revision", "config"); err != nil {
		return false, fmt.Errorf("%s: %w", layout, err)
	}
	if bytes.Equal(bytes.TrimSpace(fields["revision"]), []byte("null")) {
		return false, fmt.Errorf("%s revision must be an unsigned integer", layout)
	}
	configFields, err := snapshotObjectFields(fields["config"])
	if err != nil {
		return false, fmt.Errorf("%s config: %w", layout, err)
	}
	if err := requireSnapshotFields(configFields, "version", "content", "advanced"); err != nil {
		return false, fmt.Errorf("%s config: %w", layout, err)
	}
	advancedFields, err := snapshotObjectFields(configFields["advanced"])
	if err != nil {
		return false, fmt.Errorf("%s advanced: %w", layout, err)
	}
	if err := requireSnapshotFields(advancedFields, "roundTimings", "tokenCounts", "estimatedCost", "systemEvents", "promptEvents", "hookExits"); err != nil {
		return false, fmt.Errorf("%s advanced: %w", layout, err)
	}
	if err := requireTranscriptDisplaySnapshotBooleans(advancedFields, "roundTimings", "tokenCounts", "estimatedCost", "systemEvents", "promptEvents"); err != nil {
		return false, fmt.Errorf("%s advanced: %w", layout, err)
	}

	contentFields, err := snapshotObjectFields(configFields["content"])
	if err != nil {
		return false, fmt.Errorf("%s content: %w", layout, err)
	}
	if err := requireSnapshotFields(contentFields, "kind"); err != nil {
		return false, fmt.Errorf("%s content: %w", layout, err)
	}
	var kind appwire.TranscriptContentKind
	if err := json.Unmarshal(contentFields["kind"], &kind); err != nil {
		return false, fmt.Errorf("%s content kind: %w", layout, err)
	}
	switch kind {
	case appwire.TranscriptContentKindPreset:
		if err := requireSnapshotFields(contentFields, "level"); err != nil {
			return false, fmt.Errorf("%s content: %w", layout, err)
		}
		if _, ok := contentFields["custom"]; ok {
			return false, fmt.Errorf("%s content cannot contain both preset and custom representations", layout)
		}
	case appwire.TranscriptContentKindCustom:
		if err := requireSnapshotFields(contentFields, "custom"); err != nil {
			return false, fmt.Errorf("%s content: %w", layout, err)
		}
		if _, ok := contentFields["level"]; ok {
			return false, fmt.Errorf("%s content cannot contain both custom and preset representations", layout)
		}
		customFields, err := snapshotObjectFields(contentFields["custom"])
		if err != nil {
			return false, fmt.Errorf("%s custom: %w", layout, err)
		}
		if err := requireSnapshotFields(customFields, "toolIntent", "toolCalls", "reasoning", "expandByDefault"); err != nil {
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
