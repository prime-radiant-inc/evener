package hub

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
)

// The logical-fingerprint walk reads every resource a build is about to
// publish; a context cancelled at any of its checks must fail the walk rather
// than publish a partial fingerprint set. As with the projection build sweep,
// the check counts are measured first so no flip point is hand-calibrated.
func TestNavigationLogicalFingerprintsSurfacesCancellationAtEveryCheck(t *testing.T) {
	t.Parallel()
	projection, err := buildNavigationProjection(t.Context(), navigationCancellationInputs())
	if err != nil {
		t.Fatal(err)
	}
	counting := &cancelAfterChecksContext{Context: context.Background(), limit: math.MaxInt32}
	if _, _, err := navigationLogicalFingerprintsContext(counting, projection); err != nil {
		t.Fatalf("uncancelled fingerprint walk: %v", err)
	}
	total := counting.checks.Load()
	if total < 1 {
		t.Fatal("fixture made no context checks; the sweep would prove nothing")
	}
	for limit := int32(1); limit <= total; limit++ {
		_, _, err := navigationLogicalFingerprintsContext(&cancelAfterChecksContext{Context: context.Background(), limit: limit}, projection)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("fingerprint walk cancelled at check %d of %d returned %v, want the cancellation surfaced", limit, total, err)
		}
	}
}

// The fingerprint encoder is a structural equality hash over arbitrary
// values: every Go shape a resource can carry must encode deterministically,
// and the shapes it cannot carry must be refused, not hashed ambiguously.
func TestNavigationFingerprintEncodesEveryValueShape(t *testing.T) {
	t.Parallel()
	type shapes struct {
		When      time.Time
		Nothing   any
		Something any
		Ptr       *int
		Names     []string
		Counts    map[string]int
		Flag      bool
		Small     int8
		Unsigned  uint32
		Half      float32
		Double    float64
	}
	answer := 42
	first := shapes{
		When: time.Unix(1_700_000_000, 0).UTC(), Nothing: nil, Something: "shared",
		Ptr: &answer, Names: []string{"a", "b"}, Counts: map[string]int{"a": 1, "b": 2},
		Flag: true, Small: -3, Unsigned: 7, Half: 0.5, Double: 1.25,
	}
	same := first
	same.Counts = map[string]int{"b": 2, "a": 1}
	firstFingerprint, err := navigationLogicalFingerprintContext(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	sameFingerprint, err := navigationLogicalFingerprintContext(context.Background(), same)
	if err != nil {
		t.Fatal(err)
	}
	if firstFingerprint != sameFingerprint {
		t.Fatal("equal values with map keys in a different insertion order hashed differently")
	}
	same.Names = []string{"a", "c"}
	other, err := navigationLogicalFingerprintContext(context.Background(), same)
	if err != nil {
		t.Fatal(err)
	}
	if other == firstFingerprint {
		t.Fatal("different values hashed equal")
	}
	// A nil value encodes as its own shape instead of failing the walk.
	if _, err := navigationLogicalFingerprintContext(context.Background(), nil); err != nil {
		t.Fatalf("nil value: %v", err)
	}
	if _, err := navigationLogicalFingerprintContext(context.Background(), map[int]int{1: 2}); err == nil {
		t.Fatal("non-string map keys were hashed instead of refused")
	}
	if _, err := navigationLogicalFingerprintContext(context.Background(), make(chan int)); err == nil {
		t.Fatal("an unsupported kind was hashed instead of refused")
	}
}

// The next-state fold is where a build's fingerprints become revisions. A
// cancelled fold must fail, and a resource already at the revision ceiling
// must refuse to advance instead of wrapping past the JavaScript safe
// integer.
func TestNavigationNextStatesSurfacesCancellationAndRevisionCeiling(t *testing.T) {
	t.Parallel()
	live := navigationResourceKey{Kind: navigationResourceLive}
	needs := navigationResourceKey{Kind: navigationResourceNeedsYou}
	previous := map[navigationResourceKey]navigationResourceState{
		live:  {Revision: 4, Present: true},
		needs: {Revision: 2, Present: true},
	}
	fingerprints := map[navigationResourceKey]navigationFingerprint{
		live: {1},
	}
	counting := &cancelAfterChecksContext{Context: context.Background(), limit: math.MaxInt32}
	if _, _, err := navigationNextStatesContext(counting, previous, fingerprints, nil, nil, nil, 0); err != nil {
		t.Fatalf("uncancelled fold: %v", err)
	}
	total := counting.checks.Load()
	for limit := int32(1); limit <= total; limit++ {
		if _, _, err := navigationNextStatesContext(&cancelAfterChecksContext{Context: context.Background(), limit: limit}, previous, fingerprints, nil, nil, nil, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("fold cancelled at check %d of %d returned %v, want the cancellation surfaced", limit, total, err)
		}
	}
	atCeiling := map[navigationResourceKey]navigationResourceState{
		live: {Revision: maxNavigationSafeInteger, Present: true, Fingerprint: navigationFingerprint{9}},
	}
	changed := map[navigationResourceKey]navigationFingerprint{live: {1}}
	if _, _, err := navigationNextStatesContext(context.Background(), atCeiling, changed, nil, nil, nil, 0); err == nil {
		t.Fatal("a resource at the revision ceiling advanced past the safe integer")
	}
}

// Committing invalidation targets folds a change set into the distinct set of
// targets its dependencies address: unchanged keys contribute nothing, a
// dependency the state lost falls back to the changing key's own revision,
// and a dependency that addresses no target kind (a location) is skipped. At
// the sequence ceiling the commit refuses rather than wrapping.
func TestNavigationCommitTargetsFoldsDependenciesAndRefusesPastTheSequenceCeiling(t *testing.T) {
	t.Parallel()
	changed := navigationResourceKey{Kind: navigationResourceLive}
	unchanged := navigationResourceKey{Kind: navigationResourceNeedsYou}
	manifestDependency := navigationResourceKey{Kind: navigationResourceManifest}
	missingDependency := navigationResourceKey{Kind: navigationResourceProjects}
	locationDependency := navigationResourceKey{Kind: navigationResourceLocation}
	service := &NavigationService{
		generation: "generation",
		resources: map[navigationResourceKey]navigationResourceState{
			changed:            {Revision: 1, Present: true, Dependencies: []navigationResourceKey{manifestDependency, missingDependency, locationDependency}},
			manifestDependency: {Revision: 3, Present: true},
			locationDependency: {Revision: 5, Present: true},
		},
	}
	service.mu.Lock()
	mutation, err := service.commitTargetsLocked(map[navigationResourceKey]bool{changed: true, unchanged: false}, navigationChangeHint{AllLoadedProjects: true})
	service.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if mutation.GenerationID != "generation" {
		t.Fatalf("mutation generation = %q", mutation.GenerationID)
	}
	kinds := map[appwire.NavigationTargetKind]bool{}
	revisions := map[appwire.NavigationTargetKind]uint64{}
	for _, target := range mutation.Targets {
		kinds[target.Kind] = true
		revisions[target.Kind] = target.Revision
	}
	if !kinds[appwire.NavigationTargetManifest] {
		t.Errorf("targets = %+v, want the manifest dependency's target", mutation.Targets)
	}
	if !kinds[appwire.NavigationTargetCatalog] || revisions[appwire.NavigationTargetCatalog] != 1 {
		// The projects dependency carries no state of its own, so its target
		// must fall back to the changing key's revision rather than invent one.
		t.Errorf("targets = %+v, want the stateless projects dependency folded at the changing key's revision 1", mutation.Targets)
	}
	if !kinds[appwire.NavigationTargetAllLoadedProjects] {
		t.Errorf("targets = %+v, want the all-loaded-projects hint target", mutation.Targets)
	}
	if len(mutation.Targets) != 3 {
		t.Errorf("targets = %+v, want exactly the manifest, fallback catalog and hint targets: locations address no target", mutation.Targets)
	}
	if service.sequence != 1 {
		t.Errorf("sequence = %d, want one advance", service.sequence)
	}
	// The location kind addresses no invalidation target at all.
	if _, ok := navigationTargetForResource(locationDependency, 1); ok {
		t.Error("a location produced an invalidation target")
	}
	// At the ceiling the commit must refuse instead of wrapping.
	service.mu.Lock()
	service.sequence = maxNavigationSafeInteger
	_, err = service.commitTargetsLocked(map[navigationResourceKey]bool{changed: true}, navigationChangeHint{})
	service.mu.Unlock()
	if err == nil {
		t.Fatal("a commit at the sequence ceiling succeeded")
	}
}

// Refresh tickets are completed exactly once: a ticket another flight already
// answered is skipped, so joining callers never see a double close or a
// replayed outcome.
func TestCompleteRefreshTicketsSkipsAlreadyCompletedTickets(t *testing.T) {
	t.Parallel()
	flight := &navigationBuildFlight{}
	done := &navigationRefreshTicket{done: make(chan struct{})}
	answered := &navigationRefreshTicket{done: make(chan struct{}), completed: true, outcome: hubapi.NavigationMutation{GenerationID: "first"}}
	flight.tickets = []*navigationRefreshTicket{answered, done}
	service := &NavigationService{}
	outcome := hubapi.NavigationMutation{GenerationID: "second"}
	service.completeRefreshTicketsLocked(flight, outcome, nil)
	select {
	case <-done.done:
	default:
		t.Fatal("the fresh ticket was not completed")
	}
	if done.outcome.GenerationID != "second" {
		t.Fatalf("fresh ticket outcome = %+v, want the flight's", done.outcome)
	}
	if answered.outcome.GenerationID != "first" {
		t.Fatalf("completed ticket outcome = %+v, want its earlier answer preserved", answered.outcome)
	}
}

// The availability and not-found errors are the wire contract's status codes:
// 503 for a navigation surface that cannot be built right now, 404 for a
// resource the generation never knew.
func TestNavigationAvailabilityAndNotFoundErrorsCarryStatusCodes(t *testing.T) {
	t.Parallel()
	unavailable := navigationUnavailable(context.Canceled)
	if !errors.Is(unavailable, context.Canceled) {
		t.Fatal("availability error does not unwrap to its cause")
	}
	if coder, ok := unavailable.(interface{ StatusCode() int }); !ok || coder.StatusCode() != 503 {
		t.Fatalf("availability status = %v, want 503", unavailable)
	}
	notFound := navigationNotFoundError{known: true}
	if coder, ok := any(notFound).(interface{ StatusCode() int }); !ok || coder.StatusCode() != 404 {
		t.Fatalf("not-found status = %v, want 404", notFound)
	}
}

// A web navigation source with no server behind it is a stub that must report
// a still revision and refuse to capture, never panic: the hub runs one
// service per web server and the zero value is the failure shape.
func TestWebNavigationSourceWithoutServerRefusesToCapture(t *testing.T) {
	t.Parallel()
	source := webNavigationSource{}
	if got := source.Revision(); got != (navigationSourceRevision{}) {
		t.Fatalf("revision = %+v, want the zero revision", got)
	}
	if _, err := source.Capture(context.Background(), "generation", time.Unix(0, 0).UTC()); err == nil {
		t.Fatal("a source with no server captured a snapshot")
	}
}

// unavailableNavigationSource answers the source interface for tests that
// need a source which never succeeds.
type unavailableNavigationSource struct{}

func (unavailableNavigationSource) Revision() navigationSourceRevision {
	return navigationSourceRevision{Inputs: 1}
}

func (unavailableNavigationSource) Capture(context.Context, string, time.Time) (navigationSourceSnapshot, error) {
	return navigationSourceSnapshot{}, errors.New("capture unavailable")
}

// The service refuses reads before it ever reaches a build: no context, no
// source, and a stopped lifecycle each answer an error, and a lifecycle that
// has been stopped reports the cancellation that stopped it.
func TestNavigationServiceRefusesReadsWithoutSourceContextOrLifecycle(t *testing.T) {
	t.Parallel()
	service := newNavigationService(navigationServiceConfig{})
	if _, err := service.ensureSnapshot(nil, false, nil); err == nil { //nolint:staticcheck // a nil context is exactly the refusal under test
		t.Error("a nil context was accepted")
	}
	if _, err := service.ensureSnapshot(context.Background(), false, nil); err == nil {
		t.Error("a missing source was accepted")
	}
	stopped := newNavigationService(navigationServiceConfig{Source: unavailableNavigationSource{}})
	stopped.mu.Lock()
	stopped.lifecycleStopped = true
	stopped.mu.Unlock()
	_, err := stopped.ensureSnapshot(context.Background(), false, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped lifecycle error = %v, want the stopping cancellation", err)
	}
}

// The generation id is the ETag root: a generation function that hands back a
// value the ETag grammar refuses must disable the capability rather than
// serve an unstable navigation surface.
func TestNavigationServiceDisablesCapabilityForInvalidGeneration(t *testing.T) {
	t.Parallel()
	service := newNavigationService(navigationServiceConfig{Generation: func() (string, error) {
		return "not an ETag generation", nil
	}})
	if capability := service.Capability(); capability != nil {
		t.Fatalf("capability = %+v, want no navigation surface for an invalid generation", capability)
	}
	if _, err := service.ensureSnapshot(context.Background(), false, nil); err == nil {
		t.Error("a read was served under an invalid generation")
	}
}

func typedNavigationFingerprint(ctx context.Context, value any) (navigationFingerprint, error) {
	enc := acquireNavigationFingerprintEncoder()
	defer releaseNavigationFingerprintEncoder(enc)
	var err error
	switch typed := value.(type) {
	case hubapi.NavigationManifest:
		err = enc.writeManifest(ctx, typed)
	case hubapi.Source:
		err = enc.writeSource(ctx, typed)
	case hubapi.NavigationSessionSummary:
		err = enc.writeSessionSummary(ctx, typed)
	case hubapi.NavigationArray[hubapi.NavigationSessionSummary]:
		err = enc.writeSessionSummaries(ctx, typed)
	case []hubapi.NavigationSessionSummary:
		err = enc.writeSessionSummaries(ctx, typed)
	case hubapi.NavigationSessionLocation:
		err = enc.writeSessionLocation(ctx, typed)
	case hubapi.NavigationPinSectionDescriptor:
		err = enc.writePinSectionDescriptor(ctx, typed)
	case []hubapi.NavigationPinSectionDescriptor:
		err = enc.writePinSectionDescriptors(ctx, typed)
	case hubapi.NavigationProjectSummary:
		err = enc.writeProjectSummary(ctx, typed)
	case []hubapi.NavigationProjectSummary:
		err = enc.writeProjectSummaries(ctx, typed)
	case hubapi.NavigationProjectMember:
		err = enc.writeProjectMember(ctx, typed)
	case time.Time:
		if err = ctx.Err(); err == nil {
			err = enc.writeTime(ctx, typed)
		}
	default:
		return navigationFingerprint{}, fmt.Errorf("no typed navigation fingerprint writer for %T", value)
	}
	if err != nil {
		return navigationFingerprint{}, err
	}
	return enc.finish(), nil
}

func reflectNavigationFingerprint(tb testing.TB, value any) navigationFingerprint {
	tb.Helper()
	enc := newNavigationFingerprintEncoder()
	if err := enc.writeReflectValue(context.Background(), reflect.ValueOf(value)); err != nil {
		tb.Fatalf("reflect fingerprint %T: %v", value, err)
	}
	return enc.finish()
}

func assertEveryFieldChangesFingerprint(tb testing.TB, name string, base any) {
	tb.Helper()
	baseFP, err := typedNavigationFingerprint(context.Background(), base)
	if err != nil {
		tb.Fatalf("%s base: %v", name, err)
	}
	if reflectFP := reflectNavigationFingerprint(tb, base); baseFP != reflectFP {
		tb.Fatalf("%s typed fingerprint %x != reflect fingerprint %x", name, baseFP, reflectFP)
	}
	baseVal := reflect.ValueOf(base)
	baseType := baseVal.Type()
	for i := range baseType.NumField() {
		field := baseType.Field(i)
		mutated := reflect.New(baseType).Elem()
		mutated.Set(baseVal)
		target := mutated.Field(i)
		mutateReflectValue(tb, target)
		if reflect.DeepEqual(target.Interface(), baseVal.Field(i).Interface()) {
			tb.Fatalf("%s.%s was not mutated", name, field.Name)
		}
		got, err := typedNavigationFingerprint(context.Background(), mutated.Interface())
		if err != nil {
			tb.Fatalf("%s.%s: %v", name, field.Name, err)
		}
		if got == baseFP {
			tb.Fatalf("%s.%s mutation did not change fingerprint", name, field.Name)
		}
		if reflectFP := reflectNavigationFingerprint(tb, mutated.Interface()); got != reflectFP {
			tb.Fatalf("%s.%s typed fingerprint %x != reflect fingerprint %x", name, field.Name, got, reflectFP)
		}
	}
}

func mutateReflectValue(tb testing.TB, v reflect.Value) {
	tb.Helper()
	if v.Type() == reflect.TypeFor[time.Time]() {
		v.Set(reflect.ValueOf(v.Interface().(time.Time).Add(time.Second)))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "-mutated")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v.SetUint(v.Uint() + 1)
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
			return
		}
		v.Set(reflect.Zero(v.Type()))
	case reflect.Slice:
		elem := reflect.New(v.Type().Elem()).Elem()
		mutateReflectValue(tb, elem)
		v.Set(reflect.Append(reflect.MakeSlice(v.Type(), 0, v.Len()+1), elem))
	case reflect.Struct:
		mutateReflectValue(tb, v.Field(0))
	default:
		tb.Fatalf("unsupported mutation kind %s for %s", v.Kind(), v.Type())
	}
}

func TestNavigationTypedFingerprintMatchesReflectAndDetectsEveryField(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 123_000_000).UTC()
	created := now.Add(-time.Hour)
	turnEnded := now.Add(-5 * time.Minute)
	seen := now.Add(-2 * time.Minute)
	resumes := now.Add(15 * time.Minute)

	manifest := hubapi.NavigationManifest{
		GenerationID: "0123456789abcdef0123456789abcdef",
		Revision:     7,
		Sources: hubapi.NavigationArray[hubapi.Source]{
			{ID: "local", Label: "Local", Kind: "local", Online: true, ThreadStartIdempotency: true},
		},
		AttentionSummary: hubapi.AttentionSummary{NeedsYou: 1, Error: 2, Working: 3, Waiting: 4},
		Sections: hubapi.NavigationSections{
			Live:        hubapi.NavigationResourceDescriptor{Count: 5},
			NeedsYou:    hubapi.NavigationResourceDescriptor{Count: 6},
			PinSections: hubapi.NavigationResourceDescriptor{Count: 7},
		},
		Catalogs: hubapi.NavigationCatalogs{
			Projects:         hubapi.NavigationResourceDescriptor{Count: 8},
			ArchivedProjects: hubapi.NavigationResourceDescriptor{Count: 9},
			TestRuns:         hubapi.NavigationResourceDescriptor{Count: 10},
		},
	}
	pinDesc := hubapi.NavigationPinSectionDescriptor{ID: "pin-1", Name: "Pinned", Count: 3}
	member := hubapi.NavigationProjectMember{Key: "p1", Source: "local", WorkingDir: "/work/p1"}
	project := hubapi.NavigationProjectSummary{
		Key:             "p1",
		Name:            "Project One",
		WorkingDir:      "/work/p1",
		Repository:      "github.com/org/repo",
		RollupState:     "working",
		RollupLive:      2,
		RollupAttn:      1,
		DefaultExpanded: true,
		MoreCurrent:     3,
		MoreRecent:      4,
		MoreArchived:    5,
		Worktrees:       6,
		IsArchived:      true,
		Favorite:        true,
		Sources:         hubapi.NavigationArray[string]{"local", "remote-a"},
		Members:         hubapi.NavigationArray[hubapi.NavigationProjectMember]{member},
		SessionCount:    12,
	}
	summary := hubapi.NavigationSessionSummary{
		Ref:                "local:s1",
		HostID:             "local",
		SessionID:          "s1",
		Title:              "Title",
		Project:            "p1",
		State:              "working",
		Kind:               "session",
		Manager:            true,
		Branch:             "main",
		Favorite:           true,
		Rename:             true,
		Live:               true,
		AskPending:         true,
		AwaitingAnswer:     true,
		ApprovalPending:    true,
		ApprovalTool:       "write",
		ApprovalTarget:     "/tmp/out",
		WakePending:        true,
		Question:           &hubapi.NavigationQuestion{Text: "Continue?", Options: []string{"yes", "no"}, Count: 2},
		Failure:            &hubapi.NavigationFailure{Title: "Limit", CauseKind: "provider", Provider: "anthropic", Status: 429, ResumesAt: &resumes},
		LastMessage:        "working",
		ModelName:          "Claude",
		Dormant:            true,
		Offline:            true,
		Archived:           true,
		DeletesChildren:    true,
		UpdatedAt:          &now,
		CreatedAt:          &created,
		MoreSubagents:      2,
		Subagents:          &hubapi.NavigationSubagentTally{Running: 1, Failed: 2, Done: 3},
		OmittedDescendants: 4,
		TurnEndedAt:        &turnEnded,
		Unseen:             true,
		SeenThrough:        &seen,
		RunningJobCount:    1,
		RunningJobCommand:  "go test",
		RunningJobIntent:   "verify",
		WatchCount:         2,
		ArmedWatchCount:    1,
		Tasks:              &hubapi.NavigationTaskProgress{Total: 5, Done: 2, Cancelled: 1, CurrentID: 3, Current: "Run"},
		Children: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{
			{Ref: "local:c1", SessionID: "c1", Title: "Child"},
		},
	}
	location := hubapi.NavigationSessionLocation{
		GenerationID: "0123456789abcdef0123456789abcdef",
		Revision:     9,
		Ref:          "local:s1",
		TopLevelRef:  "local:s1",
		Catalog:      string(navigationResourceProjects),
		ProjectKey:   "p1",
		TopLevel:     true,
		Tier:         "current",
		PinSectionID: "pin-1",
		Session:      &summary,
	}

	assertEveryFieldChangesFingerprint(t, "NavigationManifest", manifest)
	assertEveryFieldChangesFingerprint(t, "Source", manifest.Sources[0])
	assertEveryFieldChangesFingerprint(t, "NavigationPinSectionDescriptor", pinDesc)
	assertEveryFieldChangesFingerprint(t, "NavigationProjectMember", member)
	assertEveryFieldChangesFingerprint(t, "NavigationProjectSummary", project)
	assertEveryFieldChangesFingerprint(t, "NavigationSessionSummary", summary)
	assertEveryFieldChangesFingerprint(t, "NavigationSessionLocation", location)

	// Nil vs non-nil zero pointers must remain distinct.
	zeroTime := time.Time{}
	nilPtrSummary := hubapi.NavigationSessionSummary{}
	nonNilPtrSummary := hubapi.NavigationSessionSummary{
		Question:    &hubapi.NavigationQuestion{},
		Failure:     &hubapi.NavigationFailure{ResumesAt: &zeroTime},
		UpdatedAt:   &zeroTime,
		CreatedAt:   &zeroTime,
		Subagents:   &hubapi.NavigationSubagentTally{},
		TurnEndedAt: &zeroTime,
		SeenThrough: &zeroTime,
		Tasks:       &hubapi.NavigationTaskProgress{},
	}
	for _, tc := range []struct {
		name string
		val  any
	}{
		{"zero_session_nil_ptrs", nilPtrSummary},
		{"zero_session_non_nil_ptrs", nonNilPtrSummary},
		{"zero_location_nil_session", hubapi.NavigationSessionLocation{}},
		{"zero_location_non_nil_session", hubapi.NavigationSessionLocation{Session: &hubapi.NavigationSessionSummary{}}},
		{"pin_slice", []hubapi.NavigationPinSectionDescriptor{pinDesc}},
		{"project_slice", []hubapi.NavigationProjectSummary{project}},
		{"session_array", hubapi.NavigationArray[hubapi.NavigationSessionSummary]{summary}},
		{"session_slice", []hubapi.NavigationSessionSummary{summary}},
		{"time", now},
	} {
		got, err := typedNavigationFingerprint(context.Background(), tc.val)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if want := reflectNavigationFingerprint(t, tc.val); got != want {
			t.Fatalf("%s: typed %x != reflect %x", tc.name, got, want)
		}
	}
	nilFP, _ := typedNavigationFingerprint(context.Background(), nilPtrSummary)
	nonNilFP, _ := typedNavigationFingerprint(context.Background(), nonNilPtrSummary)
	if nilFP == nonNilFP {
		t.Fatal("nil and non-nil zero pointer fields hashed equal")
	}

	// Verify nested pointer struct fields also flip fingerprints.
	for name, pair := range map[string][2]hubapi.NavigationSessionSummary{
		"Question.Text": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			q := *s.Question
			q.Text = "x"
			s.Question = &q
			return s
		}(summary)},
		"Question.Options": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			q := *s.Question
			q.Options = []string{"only"}
			s.Question = &q
			return s
		}(summary)},
		"Question.Count": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			q := *s.Question
			q.Count = 9
			s.Question = &q
			return s
		}(summary)},
		"Failure.Title": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			f := *s.Failure
			f.Title = "x"
			s.Failure = &f
			return s
		}(summary)},
		"Failure.CauseKind": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			f := *s.Failure
			f.CauseKind = "x"
			s.Failure = &f
			return s
		}(summary)},
		"Failure.Provider": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			f := *s.Failure
			f.Provider = "x"
			s.Failure = &f
			return s
		}(summary)},
		"Failure.Status": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			f := *s.Failure
			f.Status = 500
			s.Failure = &f
			return s
		}(summary)},
		"Failure.ResumesAt": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			f := *s.Failure
			f.ResumesAt = nil
			s.Failure = &f
			return s
		}(summary)},
		"Subagents.Running": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			st := *s.Subagents
			st.Running = 9
			s.Subagents = &st
			return s
		}(summary)},
		"Subagents.Failed": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			st := *s.Subagents
			st.Failed = 9
			s.Subagents = &st
			return s
		}(summary)},
		"Subagents.Done": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			st := *s.Subagents
			st.Done = 9
			s.Subagents = &st
			return s
		}(summary)},
		"Tasks.Total": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			tp := *s.Tasks
			tp.Total = 9
			s.Tasks = &tp
			return s
		}(summary)},
		"Tasks.Done": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			tp := *s.Tasks
			tp.Done = 9
			s.Tasks = &tp
			return s
		}(summary)},
		"Tasks.Cancelled": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			tp := *s.Tasks
			tp.Cancelled = 9
			s.Tasks = &tp
			return s
		}(summary)},
		"Tasks.CurrentID": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			tp := *s.Tasks
			tp.CurrentID = 9
			s.Tasks = &tp
			return s
		}(summary)},
		"Tasks.Current": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary {
			tp := *s.Tasks
			tp.Current = "x"
			s.Tasks = &tp
			return s
		}(summary)},
		"Children": {summary, func(s hubapi.NavigationSessionSummary) hubapi.NavigationSessionSummary { s.Children = nil; return s }(summary)},
	} {
		a, err := typedNavigationFingerprint(context.Background(), pair[0])
		if err != nil {
			t.Fatalf("%s base: %v", name, err)
		}
		b, err := typedNavigationFingerprint(context.Background(), pair[1])
		if err != nil {
			t.Fatalf("%s mutated: %v", name, err)
		}
		if a == b {
			t.Fatalf("%s mutation did not change fingerprint", name)
		}
	}
}

func TestNavigationLogicalFingerprintsMatchReflectForProjection(t *testing.T) {
	t.Parallel()
	projection, err := buildNavigationProjection(t.Context(), navigationCancellationInputs())
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := navigationLogicalFingerprintsContext(t.Context(), projection)
	if err != nil {
		t.Fatal(err)
	}
	// Independently hash the same projection resources via reflection.
	manifest, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceManifest})
	if err != nil {
		t.Fatal(err)
	}
	check := func(key navigationResourceKey, value any) {
		t.Helper()
		key = key.Semantic()
		fp, ok := got[key]
		if !ok {
			t.Fatalf("missing fingerprint for %+v", key)
		}
		if want := reflectNavigationFingerprint(t, value); fp != want {
			t.Fatalf("fingerprint mismatch for %+v: got %x want %x", key, fp, want)
		}
	}
	check(navigationResourceKey{Kind: navigationResourceManifest}, manifest)
	live, _ := navigationLogicalNodesContext(t.Context(), projection, projection.live)
	check(navigationResourceKey{Kind: navigationResourceLive}, live)
	needsYou, _ := navigationLogicalNodesContext(t.Context(), projection, projection.needsYou)
	check(navigationResourceKey{Kind: navigationResourceNeedsYou}, needsYou)
	pinCatalog := make([]hubapi.NavigationPinSectionDescriptor, 0, len(projection.pinSections))
	for _, section := range projection.pinSections {
		pinCatalog = append(pinCatalog, hubapi.NavigationPinSectionDescriptor{ID: section.id, Name: section.name, Count: section.memberCount})
		rows, _ := navigationLogicalNodesContext(t.Context(), projection, section.rows)
		check(navigationResourceKey{Kind: navigationResourcePinSection, SectionID: section.id}, rows)
	}
	check(navigationResourceKey{Kind: navigationResourcePinCatalog}, pinCatalog)
	type projectLogical struct {
		Catalog navigationResourceKind
		Project hubapi.NavigationProjectSummary
		Current hubapi.NavigationArray[hubapi.NavigationSessionSummary]
		Recent  hubapi.NavigationArray[hubapi.NavigationSessionSummary]
	}
	byKey := make(map[string][]projectLogical)
	for _, catalog := range navigationCatalogOrder() {
		projects := projection.catalogs[catalog]
		summaries := make([]hubapi.NavigationProjectSummary, 0, len(projects))
		for _, project := range projects {
			summary := projection.projectSummary(project)
			summaries = append(summaries, summary)
			current, _ := project.TierRows("current")
			recent, _ := project.TierRows("recent")
			curLogical, _ := navigationLogicalNodesContext(t.Context(), projection, current)
			recLogical, _ := navigationLogicalNodesContext(t.Context(), projection, recent)
			byKey[project.Key] = append(byKey[project.Key], projectLogical{Catalog: catalog, Project: summary, Current: curLogical, Recent: recLogical})
		}
		check(navigationResourceKey{Kind: catalog}, summaries)
	}
	for projectKey, logical := range byKey {
		check(navigationResourceKey{Kind: navigationResourceProject, ProjectKey: projectKey}, logical)
	}
	for ref, location := range projection.locations {
		check(navigationResourceKey{Kind: navigationResourceLocation, ID: ref}, location)
	}
}

func TestTruncateNavigationRunes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{"abc", 0, ""},
		{"abc", -1, ""},
		{"", 5, ""},
		{"a", 1, "a"},
		{"ab", 1, "…"},
		{"é", 1, "é"},
		{"éé", 1, "…"},
		{"abc", 3, "abc"},
		{"abcd", 3, "ab…"},
		{"αβγ", 3, "αβγ"},
		{"αβγδ", 3, "αβ…"},
		{"a\xffb", 5, "a\uFFFDb"},
		{"a\xffbc", 3, "a\uFFFD…"},
	} {
		if got := truncateNavigationRunes(tc.in, tc.limit); got != tc.want {
			t.Errorf("truncateNavigationRunes(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

func navigationBenchmarkProjection(tb testing.TB) navigationProjection {
	tb.Helper()
	metas, projects, now := navigationTreeMetaFixture(tb)
	tree := hubcore.BuildTreeAt(metas, nil, nil, now, projects)
	inputs := navigationBuildInputs{
		GenerationID: "0123456789abcdef0123456789abcdef",
		Tree:         tree,
	}
	projection, err := buildNavigationProjection(tb.Context(), inputs)
	if err != nil {
		tb.Fatal(err)
	}
	return projection
}

func BenchmarkNavigationLogicalFingerprint(b *testing.B) {
	now := time.Unix(1_700_000_000, 123_000_000).UTC()
	turnEnd := now.Add(-5 * time.Minute)
	resumes := now.Add(15 * time.Minute)
	summary := hubapi.NavigationSessionSummary{
		Ref:               "local:01ARZ3NDEKTSV4RRFFQ69G5FAV",
		HostID:            "local",
		SessionID:         "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Title:             "Investigate navigation fingerprint hotspot",
		Project:           "project-0",
		State:             "running",
		Kind:              "session",
		Manager:           true,
		Branch:            "perf/cpu-hotspots",
		Live:              true,
		WakePending:       true,
		Question:          &hubapi.NavigationQuestion{Text: "Proceed with option A?", Options: []string{"Yes", "No"}, Count: 1},
		Failure:           &hubapi.NavigationFailure{Title: "Usage limit", CauseKind: "rateLimit", Provider: "anthropic", Status: 429, ResumesAt: &resumes},
		LastMessage:       "Running benchmark baseline against hub-scale tree.",
		ModelName:         "Claude Sonnet",
		UpdatedAt:         &now,
		CreatedAt:         &now,
		TurnEndedAt:       &turnEnd,
		Subagents:         &hubapi.NavigationSubagentTally{Running: 2, Failed: 0, Done: 5},
		RunningJobCount:   1,
		RunningJobCommand: "go test -bench .",
		RunningJobIntent:  "measure fingerprint baseline",
		Tasks:             &hubapi.NavigationTaskProgress{Total: 4, Done: 2, CurrentID: 3, Current: "Encode typed structs"},
		Children:          hubapi.NavigationArray[hubapi.NavigationSessionSummary]{},
	}
	location := hubapi.NavigationSessionLocation{
		GenerationID: "0123456789abcdef0123456789abcdef",
		Ref:          summary.Ref,
		TopLevelRef:  summary.Ref,
		Catalog:      string(navigationResourceProjects),
		ProjectKey:   "project-0",
		TopLevel:     true,
		Tier:         "current",
		Session:      &summary,
	}
	b.Run("Location", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			enc := acquireNavigationFingerprintEncoder()
			if err := enc.writeSessionLocation(b.Context(), location); err != nil {
				releaseNavigationFingerprintEncoder(enc)
				b.Fatal(err)
			}
			_ = enc.finish()
			releaseNavigationFingerprintEncoder(enc)
		}
	})
	b.Run("Projection", func(b *testing.B) {
		projection := navigationBenchmarkProjection(b)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, _, err := navigationLogicalFingerprintsContext(b.Context(), projection); err != nil {
				b.Fatal(err)
			}
		}
	})
}
