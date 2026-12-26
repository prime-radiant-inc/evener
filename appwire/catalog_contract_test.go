package appwire

import (
	"maps"
	"reflect"
	"slices"
	"testing"
)

// methodContract is one row of the catalog contract: the scope, the param and
// result types, and the arms registered in MethodResultArms when the result is
// a union. Nil arms mean the result is a single struct, which must not be
// registered as a union.
type methodContract struct {
	scope  MethodScope
	params any
	result any
	arms   []string
}

// methodContracts pins the scope, param and result types of the catalog
// entries a feature's wire contract depends on. The rules every entry
// follows (a unique name, non-nil types, a summary) are
// TestMethodCatalogWellFormed's; a row is what a change to that one method's
// wire contract must not break.
var methodContracts = map[string]methodContract{
	// The handshake and reserved methods stay off the routers.
	MethodInitialize:          {ScopeConnection, InitializeParams{}, InitializeResponse{}, nil},
	MethodPing:                {ScopeConnection, EmptyParams{}, EmptyResponse{}, nil},
	MethodThreadTurnItemsList: {ScopeUnimplemented, ThreadTurnItemsListParams{}, ThreadTurnItemsListResponse{}, nil},

	// The hub owns the daemon inventory list, both serve retire, and only the
	// daemon serves status.
	MethodEvenerDaemonList:   {ScopeHub, DaemonListParams{}, DaemonListResponse{}, nil},
	MethodEvenerDaemonRetire: {ScopeBoth, DaemonRetireParams{}, DaemonRetireResponse{}, nil},
	MethodEvenerDaemonStatus: {ScopeDaemon, DaemonStatusParams{}, DaemonStatusResponse{}, nil},

	MethodEvenerGitHead:           {ScopeHub, GitHeadParams{}, GitHeadResponse{}, nil},
	MethodEvenerMobilePairing:     {ScopeHub, MobilePairingParams{}, MobilePairingResponse{}, nil},
	MethodEvenerSearch:            {ScopeHub, SearchParams{}, SearchResponse{}, nil},
	MethodEvenerSpawnSlashCatalog: {ScopeHub, SpawnSlashCatalogParams{}, SpawnSlashCatalogResponse{}, nil},
	MethodEvenerPluginPreview:     {ScopeHub, PluginPreviewParams{}, PluginPreviewResponse{}, nil},
	MethodEvenerNavigationRead:    {ScopeHub, NavigationReadParams{}, NavigationReadResponse{}, nil},
	MethodEvenerMarketplaceEdit:   {ScopeHub, MarketplaceEditParams{}, MarketplaceListResponse{}, nil},
	MethodEvenerFilesSearch:       {ScopeHub, FilesSearchParams{}, FilesSearchResponse{}, nil},

	MethodEvenerPinSectionRename: {ScopeHub, PinSectionRenameParams{}, PinSectionRenameResponse{}, nil},
	MethodEvenerPinSectionDelete: {ScopeHub, PinSectionDeleteParams{}, PinSectionDeleteResponse{}, nil},
	MethodEvenerSessionPinAssign: {ScopeHub, SessionPinAssignParams{}, SessionPinAssignResponse{}, nil},
	MethodEvenerSessionPinUnpin:  {ScopeHub, SessionPinUnpinParams{}, SessionPinUnpinResponse{}, nil},

	MethodEvenerSettingsTranscriptDisplayGet:   {ScopeHub, EmptyParams{}, TranscriptDisplayDefaults{}, nil},
	MethodEvenerSettingsTranscriptDisplayPatch: {ScopeHub, TranscriptDisplayDefaultsPatchParams{}, TranscriptDisplayPatchResponse{}, nil},
	MethodEvenerSettingsKeybindingsGet:         {ScopeHub, EmptyParams{}, KeybindingsOverrides{}, nil},
	MethodEvenerSettingsKeybindingsPatch:       {ScopeHub, KeybindingsPatchParams{}, KeybindingsOverrides{}, nil},
	MethodEvenerSettingsAgentsDocGet:           {ScopeHub, EmptyParams{}, AgentsDocResponse{}, nil},
	MethodEvenerSettingsAgentsDocSet:           {ScopeHub, AgentsDocSetParams{}, AgentsDocResponse{}, nil},

	MethodEvenerMCPOverview:      {ScopeHub, MCPOverviewParams{}, SettingsMCPOverview{}, nil},
	MethodMCPServerOAuthLogin:    {ScopeHub, MCPServerOAuthLoginParams{}, MCPServerOAuthLoginResponse{}, nil},
	MethodMCPServerOAuthComplete: {ScopeHub, MCPServerOAuthCompleteParams{}, MCPServerOAuthCompleteResponse{}, nil},
	MethodMCPServerOAuthLogout:   {ScopeHub, MCPServerOAuthLogoutParams{}, MCPServerOAuthLogoutResponse{}, nil},

	// Every host method is hub-scoped. Plan's result is a union over its two
	// arms; the others return one struct.
	MethodEvenerHostDeploy:     {ScopeHub, HostDeployParams{}, HostDeployResponse{}, nil},
	MethodEvenerHostRestart:    {ScopeHub, HostRestartParams{}, HostRestartResponse{}, nil},
	MethodEvenerHostOperations: {ScopeHub, HostOperationsParams{}, HostOperationsResponse{}, nil},
	MethodEvenerHostRunning:    {ScopeHub, HostRunningParams{}, HostRunningResponse{}, nil},
	MethodEvenerHostPlan:       {ScopeHub, HostPlanParams{}, HostPlanResult{}, []string{"HostPlanPlanned", "HostPlanNoToken"}},

	MethodEvenerThreadNameSet: {ScopeBoth, ThreadNameSetParams{}, EmptyResponse{}, nil},
	MethodNotesHumanSet:       {ScopeBoth, NotesHumanSetParams{}, NotesHumanSetResponse{}, nil},
	MethodUrlsRemove:          {ScopeBoth, UrlsRemoveParams{}, UrlsRemoveResponse{}, nil},
	MethodEvenerJobsList:      {ScopeBoth, JobsListParams{}, JobsListResponse{}, nil},
	MethodEvenerJobsOutput:    {ScopeBoth, JobsOutputParams{}, JobsOutputResponse{}, nil},

	MethodEvenerThreadActivityRead:  {ScopeBoth, SessionActivityReadParams{}, SessionActivitySummary{}, nil},
	MethodEvenerThreadDelegatesList: {ScopeBoth, SessionActivityListParams{}, SessionDelegatesResponse{}, nil},
	MethodEvenerThreadJobsList:      {ScopeBoth, SessionActivityListParams{}, SessionJobsResponse{}, nil},
	MethodEvenerThreadWatchesList:   {ScopeBoth, SessionActivityListParams{}, SessionWatchesResponse{}, nil},
}

func TestMethodCatalogContracts(t *testing.T) {
	methods := map[string]MethodSpec{}
	for _, m := range Methods {
		methods[m.Name] = m
	}
	for _, name := range slices.Sorted(maps.Keys(methodContracts)) {
		want := methodContracts[name]
		t.Run(name, func(t *testing.T) {
			got, ok := methods[name]
			if !ok {
				t.Fatalf("method catalog missing %q", name)
			}
			if got.Scope != want.scope {
				t.Errorf("scope = %q, want %q", got.Scope, want.scope)
			}
			if reflect.TypeOf(got.Params) != reflect.TypeOf(want.params) {
				t.Errorf("params type = %T, want %T", got.Params, want.params)
			}
			if reflect.TypeOf(got.Result) != reflect.TypeOf(want.result) {
				t.Errorf("result type = %T, want %T", got.Result, want.result)
			}
			var arms []string
			for _, arm := range MethodResultArms[name] {
				typ := reflect.TypeOf(arm)
				if typ == nil || typ.Kind() != reflect.Struct {
					t.Errorf("union arm %v is not a named struct", arm)
					continue
				}
				arms = append(arms, typ.Name())
			}
			if !slices.Equal(arms, want.arms) {
				t.Errorf("union arms = %v, want %v", arms, want.arms)
			}
		})
	}
}

// TestMethodResultArmsNameCatalogMethods guards the union registration: a
// method registered with no arms, or under a name the catalog does not define,
// would silently lose its union rendering in the generated protocol doc.
func TestMethodResultArmsNameCatalogMethods(t *testing.T) {
	for name, registered := range MethodResultArms {
		if len(registered) == 0 {
			t.Errorf("method %q is registered as a union with no arms", name)
		}
		if !slices.ContainsFunc(Methods, func(m MethodSpec) bool { return m.Name == name }) {
			t.Errorf("the union registration names %q, which the catalog does not define", name)
		}
	}
}
