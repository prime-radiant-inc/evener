package appwiregen

import (
	"slices"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
)

// NavigationRESTRoots are the hub navigation shapes clients decode that no
// catalog entry names directly: evener/navigation/read carries them as raw
// JSON, and mutation receipts carry NavigationMutation. Generators register
// them as roots beside the catalog so their types are emitted too.
var NavigationRESTRoots = []any{
	hubapi.NavigationManifest{},
	hubapi.NavigationSectionResource{},
	hubapi.NavigationPinSectionCatalog{},
	hubapi.NavigationProjectCatalog{},
	hubapi.NavigationProjectResource{},
	hubapi.NavigationProjectPage{},
	hubapi.NavigationSessionLocation{},
	hubapi.NavigationSessionSummary{},
	hubapi.NavigationEntityRecord{},
	hubapi.NavigationContainerOwner{},
	hubapi.NavigationOrderContainer{},
	hubapi.NavigationSnapshot{},
	hubapi.NavigationDelta{},
	appwire.NavigationMutation{},
}

// ErrorDataRoots are every struct the hub attaches as a JSON-RPC error's
// data. No catalog entry names them, because a method's error data depends on
// the refusal, not the method; a client picks the type by evenerErrorInfo.
var ErrorDataRoots = []any{
	appwire.ErrorData{},
	appwire.ConcurrentEditErrorData{},
	appwire.HistoryReadErrorData{},
	appwire.HostBusyOperationErrorData{},
	appwire.HostFieldErrorData{},
	appwire.HarnessMissingErrorData{},
	appwire.JobOutputPrunedErrorData{},
	appwire.KeybindingsConflictData{},
	appwire.KeybindingsPostRenameData{},
	appwire.LifecycleErrorData{},
	appwire.MarketplaceRemoveAppliedData{},
	appwire.MarketplaceUnregisteredCloneRemainsData{},
	appwire.ProbeFailedErrorData{},
	appwire.ProjectDeleteConflictData{},
	appwire.RemnantOpenErrorData{},
	appwire.StaleEntryErrorData{},
	appwire.TeardownUnknownKeyErrorData{},
	appwire.ThreadStartPartialErrorData{},
	appwire.TombstoneCapacityErrorData{},
	appwire.TranscriptDisplayConflictData{},
	appwire.TranscriptDisplayPostApplyData{},
	appwire.TranscriptItemChangedErrorData{},
	appwire.TranscriptTurnNotFoundErrorData{},
}

// ErrorEnvelopeRoots are the JSON-RPC error object a failed call answers
// with, whose data is one of ErrorDataRoots.
var ErrorEnvelopeRoots = []any{
	appwire.WireError{},
}

// NavigationMetadataRoots are the per-resource metadata objects inside an
// evener/navigation/read snapshot, which NavigationSnapshot carries as raw
// JSON. The TypeScript generator does not register them.
var NavigationMetadataRoots = []any{
	hubapi.NavigationSectionMetadata{},
	hubapi.NavigationPinSectionCatalogMetadata{},
	hubapi.NavigationProjectCatalogMetadata{},
	hubapi.NavigationProjectMetadata{},
	hubapi.NavigationProjectPageMetadata{},
	hubapi.NavigationSessionLocationMetadata{},
}

// BootstrapRESTRoots are the unauthenticated HTTP bodies a device exchanges
// before it holds a credential: the device pairing claim and its reply
// (POST /api/device-pairing) and the health reply (GET /api/health).
var BootstrapRESTRoots = []any{
	appwire.DevicePairingClaimParams{},
	appwire.DevicePairingClaimResponse{},
	hubapi.HealthResponse{},
}

// UncataloguedRoots returns every wire type the catalog's entries do not name
// but a client still has to decode or send.
func UncataloguedRoots() []any {
	return slices.Concat(appwire.AllJobActivityTypes, NavigationRESTRoots, ErrorDataRoots, ErrorEnvelopeRoots, NavigationMetadataRoots, BootstrapRESTRoots)
}
