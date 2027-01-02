package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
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

const (
	aliasRootID     = "01ROOT00000000000000000000"
	aliasOtherID    = "01OTHER0000000000000000000"
	aliasForkOrigID = "01FORKORIG0000000000000000"
	aliasContID     = "01CONTINUATION000000000000"
	aliasSubID      = "01SUBAGENT0000000000000000"
	aliasNestedID   = "01NESTEDSUB00000000000000"
)

// aliasParents is the test stand-in for the hub's meta lookup: child id to the
// id of the row it hangs under (a subagent's parent, or a fork original's
// continuation).
type aliasParents map[string]string

func (p aliasParents) parent(_ context.Context, ref string) (string, string, error) {
	ref = hubRefFromTreeNodeID(ref).ThreadID
	next := p[ref]
	kind := "subagent"
	if ref == aliasForkOrigID {
		kind = "fork"
	}
	return next, kind, nil
}

func aliasNode(id, title string, now time.Time, children ...hubcore.TreeNode) hubcore.TreeNode {
	return hubcore.TreeNode{ID: id, Title: title, Project: "p1", Kind: "session", State: "idle", UpdatedAt: now.Add(-time.Hour), Children: children}
}

func aliasSetRows(source *testNavigationSource, rows ...hubcore.TreeNode) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.inputs.Tree.Projects[0].Current = rows
	source.revision++
}

func aliasService(t *testing.T, parents aliasParents, rows ...hubcore.TreeNode) (*NavigationService, *testNavigationSource) {
	t.Helper()
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	aliasSetRows(source, rows...)
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.SubagentParent = parents.parent
	})
	return service, source
}

func aliasRefresh(t *testing.T, service *NavigationService) hubapi.NavigationMutation {
	t.Helper()
	mutation, err := service.Refresh(t.Context(), navigationChangeHint{Projects: []string{"p1"}})
	if err != nil {
		t.Fatal(err)
	}
	return mutation
}

func aliasRead(t *testing.T, service *NavigationService, id string, base *appwire.NavigationReadBase) appwire.NavigationReadResponse {
	t.Helper()
	key := navigationResourceKey{Kind: navigationResourceLocation, ID: "local:" + id}
	result, err := service.readV3(t.Context(), key, base)
	if err != nil {
		t.Fatalf("read location %s: %v", id, err)
	}
	return result.Response
}

func aliasBase(response appwire.NavigationReadResponse) *appwire.NavigationReadBase {
	return &appwire.NavigationReadBase{GenerationID: response.GenerationID, Revision: response.Revision, ETag: response.ETag}
}

func aliasLocation(t *testing.T, service *NavigationService, id string) hubapi.NavigationSessionLocation {
	t.Helper()
	key := navigationResourceKey{Kind: navigationResourceLocation, ID: "local:" + id}
	_, versioned, projection, err := service.versionedCore(t.Context(), key)
	if err != nil {
		t.Fatalf("versionedCore %s: %v", id, err)
	}
	object, _, err := projection.Resource(versioned)
	if err != nil {
		t.Fatal(err)
	}
	location, ok := object.(hubapi.NavigationSessionLocation)
	if !ok {
		t.Fatalf("resource is %T, want a location", object)
	}
	return location
}

func TestNavigationLocationAliasResolvesUnindexedSubagentToItsRoot(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	service, _ := aliasService(t, aliasParents{aliasSubID: aliasRootID}, aliasNode(aliasRootID, "root", now))

	location := aliasLocation(t, service, aliasSubID)
	root := aliasLocation(t, service, aliasRootID)
	if location.Ref != "local:"+aliasSubID || location.TopLevel || location.TopLevelRef != root.Ref {
		t.Fatalf("alias identity = %+v, want the child routed to root %s", location, root.Ref)
	}
	if location.ProjectKey != root.ProjectKey || location.Tier != root.Tier || location.PinSectionID != "" {
		t.Fatalf("alias placement = %+v, want root's project %q and tier %q with no pin section", location, root.ProjectKey, root.Tier)
	}
	if location.Session == nil || location.Session.Ref != location.Ref || location.Session.SessionID != aliasSubID || location.Session.Kind != "subagent" || location.Session.Live {
		t.Fatalf("alias session = %+v, want a subagent identity for the child", location.Session)
	}
	if response := aliasRead(t, service, aliasSubID, nil); response.Status != "ok" || response.Revision == 0 {
		t.Fatalf("alias read = %+v, want ok with a revision", response)
	}
}

// A subagent of a fork-superseded original routes to the continuation row that
// carries the original as a child, and copies that row's own top_level_ref.
func TestNavigationLocationAliasFollowsForkContinuationToTopLevelRow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	original := aliasNode(aliasForkOrigID, "original", now)
	original.Kind = "fork"
	continuation := aliasNode(aliasContID, "continuation", now, original)

	t.Run("original indexed as a nested row", func(t *testing.T) {
		service, _ := aliasService(t, aliasParents{aliasSubID: aliasForkOrigID}, continuation)
		location := aliasLocation(t, service, aliasSubID)
		if location.TopLevelRef != "local:"+aliasContID || location.TopLevel {
			t.Fatalf("alias = %+v, want the continuation as top-level row", location)
		}
	})
	t.Run("original not indexed", func(t *testing.T) {
		service, _ := aliasService(t, aliasParents{aliasSubID: aliasForkOrigID, aliasForkOrigID: aliasContID}, aliasNode(aliasContID, "continuation", now))
		location := aliasLocation(t, service, aliasSubID)
		if location.TopLevelRef != "local:"+aliasContID || location.TopLevel {
			t.Fatalf("alias = %+v, want the continuation as top-level row", location)
		}
	})
	t.Run("nested subagent chain", func(t *testing.T) {
		service, _ := aliasService(t, aliasParents{aliasNestedID: aliasSubID, aliasSubID: aliasRootID}, aliasNode(aliasRootID, "root", now))
		if location := aliasLocation(t, service, aliasNestedID); location.TopLevelRef != "local:"+aliasRootID {
			t.Fatalf("alias = %+v, want the root", location)
		}
	})
}

// Unknown, orphaned and unresolvable refs answer a real gone response, not a
// retryable "navigation unavailable" error.
func TestNavigationLocationAliasUnresolvableRefsAreGone(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	cases := map[string]aliasParents{
		"unknown ref":              {},
		"orphan, parent unknown":   {aliasSubID: aliasOtherID},
		"parent cycle":             {aliasSubID: aliasNestedID, aliasNestedID: aliasSubID},
		"chain ends below no root": {aliasSubID: aliasNestedID, aliasNestedID: aliasOtherID},
	}
	for name, parents := range cases {
		t.Run(name, func(t *testing.T) {
			service, _ := aliasService(t, parents, aliasNode(aliasRootID, "root", now))
			gone := aliasRead(t, service, aliasSubID, nil)
			if gone.Status != "gone" || gone.Data != nil || gone.GenerationID == "" || gone.ETag == "" {
				t.Fatalf("response = %+v, want gone with generation and etag", gone)
			}
			if again := aliasRead(t, service, aliasSubID, aliasBase(gone)); again.Status != "not_modified" {
				t.Fatalf("gone re-read = %+v, want not_modified against the gone base", again)
			}
		})
	}
}

func TestNavigationLocationAliasRevisionStaysMonotonicAcrossIndexedPath(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	parents := aliasParents{aliasSubID: aliasRootID}
	withChild := aliasNode(aliasRootID, "root", now, aliasNode(aliasSubID, "child", now))
	service, source := aliasService(t, parents, withChild)

	indexed := aliasRead(t, service, aliasSubID, nil)
	if indexed.Status != "ok" {
		t.Fatalf("indexed read = %+v", indexed)
	}
	// Give the root's location a few revisions so a naive alias revision (the
	// root's own) is far from the child's indexed one.
	previous := indexed.Revision
	for _, title := range []string{"one", "two", "three"} {
		aliasSetRows(source, aliasNode(aliasRootID, title, now, aliasNode(aliasSubID, "child "+title, now)))
		aliasRefresh(t, service)
		current := aliasRead(t, service, aliasSubID, nil)
		if current.Revision <= previous {
			t.Fatalf("indexed revision %d after %d", current.Revision, previous)
		}
		previous = current.Revision
	}

	// The child row is dropped: the key moves from the indexed path to the alias.
	aliasSetRows(source, aliasNode(aliasRootID, "dropped", now))
	aliasRefresh(t, service)
	alias := aliasRead(t, service, aliasSubID, nil)
	if alias.Status != "ok" || alias.Revision <= previous {
		t.Fatalf("alias revision %d after indexed %d, want it to move forward", alias.Revision, previous)
	}
	if base := aliasRead(t, service, aliasSubID, aliasBase(alias)); base.Status != "not_modified" {
		t.Fatalf("alias re-read = %+v, want not_modified", base)
	}

	// The root's location moves: the alias moves with it.
	aliasSetRows(source, aliasNode(aliasRootID, "renamed", now))
	aliasRefresh(t, service)
	moved := aliasRead(t, service, aliasSubID, aliasBase(alias))
	if moved.Status == "not_modified" || moved.Revision <= alias.Revision {
		t.Fatalf("after root change = %+v, want a later revision than %d", moved, alias.Revision)
	}

	// The child row returns: the indexed path continues past the alias revision.
	aliasSetRows(source, aliasNode(aliasRootID, "renamed", now, aliasNode(aliasSubID, "child", now)))
	aliasRefresh(t, service)
	back := aliasRead(t, service, aliasSubID, aliasBase(moved))
	if back.Status != "ok" || back.Revision <= moved.Revision {
		t.Fatalf("indexed again = %+v, want a revision past alias %d", back, moved.Revision)
	}
}

// A child first served by alias and indexed afterwards must not restart low.
func TestNavigationLocationAliasToFreshIndexedKeyIsMonotonic(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	service, source := aliasService(t, aliasParents{aliasSubID: aliasRootID}, aliasNode(aliasRootID, "root", now))
	for _, title := range []string{"one", "two", "three"} {
		aliasSetRows(source, aliasNode(aliasRootID, title, now))
		aliasRefresh(t, service)
	}
	alias := aliasRead(t, service, aliasSubID, nil)
	aliasSetRows(source, aliasNode(aliasRootID, "three", now, aliasNode(aliasSubID, "child", now)))
	aliasRefresh(t, service)
	indexed := aliasRead(t, service, aliasSubID, aliasBase(alias))
	if indexed.Status != "ok" || indexed.Revision <= alias.Revision {
		t.Fatalf("indexed = %+v, want a revision past alias %d", indexed, alias.Revision)
	}
}

// An open child location must learn when its root's location changes: the root
// change invalidates the target the child's alias shares, and both keys move in
// the same commit.
func TestNavigationLocationAliasMovesWithRootInTheSameInvalidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	service, source := aliasService(t, aliasParents{aliasSubID: aliasRootID}, aliasNode(aliasRootID, "root", now), aliasNode(aliasOtherID, "other", now))
	before := aliasRead(t, service, aliasSubID, nil)

	// A change to an unrelated root's title leaves this root's location alone.
	aliasSetRows(source, aliasNode(aliasRootID, "root", now), aliasNode(aliasOtherID, "other renamed", now))
	aliasRefresh(t, service)
	if same := aliasRead(t, service, aliasSubID, aliasBase(before)); same.Status != "not_modified" {
		t.Fatalf("unrelated change = %+v, want not_modified", same)
	}

	aliasSetRows(source, aliasNode(aliasRootID, "root renamed", now), aliasNode(aliasOtherID, "other renamed", now))
	mutation := aliasRefresh(t, service)
	found := false
	for _, target := range mutation.Targets {
		if target.Kind == appwire.NavigationTargetProject && target.ProjectKey == "p1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("root change targets = %+v, want the root's project", mutation.Targets)
	}
	after := aliasRead(t, service, aliasSubID, aliasBase(before))
	root := aliasRead(t, service, aliasRootID, nil)
	if after.Status == "not_modified" || after.Revision <= before.Revision || root.Revision == 0 {
		t.Fatalf("after root change alias = %+v, want a later revision", after)
	}
}

func TestWebNavigationSubagentParentRejectsMalformedRef(t *testing.T) {
	web := &WebServer{}
	parent, kind, err := web.navigationSubagentParent(t.Context(), ":")
	if err == nil || parent != "" || kind != "" {
		t.Fatalf("malformed ancestry lookup = %q, %q, %v", parent, kind, err)
	}
}

func TestWebNavigationSubagentParentHops(t *testing.T) {
	root, sub, orig, cont, lone := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
	live, dead, inproc, stale, unknown := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
	past := hubcore.NewPastIndex("")
	past.SeedForTest([]schema.SessionMeta{
		{ID: root, ProfileID: "local"},
		{ID: sub, ProfileID: "local", IsSubagent: true, ParentSessionID: root},
		{ID: orig, ProfileID: "local", ForkLabel: "before edit"},
		{ID: cont, ProfileID: "local", ParentSessionID: orig},
		{ID: lone, ProfileID: "local", ForkLabel: "no continuation"},
	})
	parent := liveActivityEntry(1, live, appwire.ThreadStatusActive, nil)
	parent.RunningSubagentIDs = []string{inproc}
	crashed := liveActivityEntry(2, dead, "errored", nil)
	crashed.Crashed = true
	crashed.RunningSubagentIDs = []string{stale}
	web := &WebServer{cfg: hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries(parent, crashed)}}

	cases := []struct {
		ref, want, kind string
		ok              bool
	}{
		{"local:" + sub, root, "subagent", true},
		{"local:" + orig, cont, "fork", true},
		{"local:" + inproc, live, "subagent", true},
		{"local:" + root, "", "", false},
		{"local:" + cont, "", "", false},
		{"local:" + lone, "", "", false},
		{"local:" + stale, "", "", false},
		{"local:" + unknown, "", "", false},
		{"remote:" + sub, "", "", false},
	}
	for _, tc := range cases {
		got, kind, err := web.navigationSubagentParent(t.Context(), tc.ref)
		if err != nil {
			t.Fatal(err)
		}
		ok := got != ""
		if got != tc.want || ok != tc.ok || (ok && kind != tc.kind) {
			t.Errorf("navigationSubagentParent(%q) = %q, %q, %v; want %q, %q, %v", tc.ref, got, kind, ok, tc.want, tc.kind, tc.ok)
		}
	}
}

// An alias that later stops resolving answers gone at a revision the client
// accepts (never below the alias it replaces), and stays put while gone.
func TestNavigationLocationAliasToGoneIsMonotonic(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	service, source := aliasService(t, aliasParents{aliasSubID: aliasRootID}, aliasNode(aliasRootID, "root", now))
	for _, title := range []string{"one", "two", "three"} {
		aliasSetRows(source, aliasNode(aliasRootID, title, now))
		aliasRefresh(t, service)
	}
	alias := aliasRead(t, service, aliasSubID, nil)
	aliasSetRows(source, aliasNode(aliasOtherID, "other", now))
	aliasRefresh(t, service)
	gone := aliasRead(t, service, aliasSubID, aliasBase(alias))
	if gone.Status != "gone" || gone.Revision <= alias.Revision {
		t.Fatalf("gone = %+v, want a revision past alias %d", gone, alias.Revision)
	}
	if again := aliasRead(t, service, aliasSubID, aliasBase(gone)); again.Status != "not_modified" {
		t.Fatalf("gone re-read = %+v, want not_modified", again)
	}
	aliasSetRows(source, aliasNode(aliasRootID, "back", now))
	aliasRefresh(t, service)
	back := aliasRead(t, service, aliasSubID, aliasBase(gone))
	if back.Status != "ok" || back.Revision <= gone.Revision {
		t.Fatalf("resolved again = %+v, want a revision past gone %d", back, gone.Revision)
	}
}

func TestNavigationLocationAliasKeepsForkKind(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	service, _ := aliasService(t, aliasParents{aliasForkOrigID: aliasContID}, aliasNode(aliasContID, "continuation", now))
	location := aliasLocation(t, service, aliasForkOrigID)
	if location.Session == nil || location.Session.Kind != "fork" || location.TopLevelRef != "local:"+aliasContID {
		t.Fatalf("alias = %+v, want a fork routed to the continuation", location)
	}
}

// Forgetting alias history at the memory bound must not let a later answer
// fall below what was served before.
func TestNavigationLocationAliasRevisionSurvivesMemoryOverflow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	parents := aliasParents{aliasSubID: aliasRootID}
	others := make([]string, maxNavigationAliasServed)
	for index := range others {
		others[index] = fmt.Sprintf("01OVERFLOW%016d", index)
		parents[others[index]] = aliasRootID
	}
	service, source := aliasService(t, parents, aliasNode(aliasRootID, "root", now))
	for _, title := range []string{"one", "two", "three"} {
		aliasSetRows(source, aliasNode(aliasRootID, title, now))
		aliasRefresh(t, service)
	}
	alias := aliasRead(t, service, aliasSubID, nil)
	for _, id := range others {
		aliasRead(t, service, id, nil)
	}
	aliasSetRows(source, aliasNode(aliasOtherID, "other", now))
	aliasRefresh(t, service)
	gone := aliasRead(t, service, aliasSubID, aliasBase(alias))
	if gone.Status != "gone" || gone.Revision <= alias.Revision {
		t.Fatalf("gone after overflow = %+v, want a revision past alias %d", gone, alias.Revision)
	}
}

func TestNavigationAbsentTombstonesClearDepsAndPreserveMonotonicRevision(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	total := maxNavigationAbsentLocations + 5
	rows := make([]hubcore.TreeNode, total)
	ids := make([]string, total)
	for i := range total {
		ids[i] = fmt.Sprintf("01EPHEMERAL%015d", i)
		rows[i] = aliasNode(ids[i], "initial", now)
	}
	service, source := aliasService(t, nil, rows...)
	aliasRefresh(t, service)

	// Record the present revision for the location that will be evicted first.
	firstID := ids[0]
	before := aliasRead(t, service, firstID, nil)
	if before.Status != "ok" {
		t.Fatalf("initial read = %+v, want ok", before)
	}

	// Remove all ephemeral rows and add one survivor so the project stays present.
	survivor := aliasNode(aliasOtherID, "survivor", now)
	aliasSetRows(source, survivor)
	mutation := aliasRefresh(t, service)

	// Project invalidation target must still have been emitted on the removal refresh.
	sawProjectTarget := false
	for _, target := range mutation.Targets {
		if target.Kind == appwire.NavigationTargetProject && target.ProjectKey == "p1" {
			sawProjectTarget = true
			break
		}
	}
	if !sawProjectTarget {
		t.Fatalf("removal refresh targets = %+v, want project p1 target", mutation.Targets)
	}

	service.mu.Lock()
	absentLocations := 0
	maxEvictedFloor := service.absentLocationFloor
	for key, state := range service.resources {
		if !state.Present && state.Dependencies != nil {
			t.Fatalf("absent resource %+v retained %d dependencies", key, len(state.Dependencies))
		}
		if !state.Present && key.Kind == navigationResourceLocation {
			absentLocations++
		}
	}
	_, stillPresent := service.resources[navigationResourceKey{Kind: navigationResourceLocation, ID: "local:" + firstID}]
	service.mu.Unlock()

	if absentLocations != maxNavigationAbsentLocations {
		t.Fatalf("absentLocations=%d, want cap %d", absentLocations, maxNavigationAbsentLocations)
	}
	if stillPresent {
		t.Fatalf("expected %s tombstone to be pruned past cap", firstID)
	}
	if maxEvictedFloor <= before.Revision {
		t.Fatalf("absentLocationFloor=%d, want > pre-removal revision %d", maxEvictedFloor, before.Revision)
	}

	// Reading the evicted location while absent stays strictly monotonic.
	gone := aliasRead(t, service, firstID, aliasBase(before))
	if gone.Status != "gone" || gone.Revision <= before.Revision {
		t.Fatalf("gone after tombstone prune = %+v, want revision > %d", gone, before.Revision)
	}

	// Reappearing the evicted location advances strictly past the gone revision.
	aliasSetRows(source, survivor, aliasNode(firstID, "returned", now))
	aliasRefresh(t, service)
	returned := aliasRead(t, service, firstID, aliasBase(gone))
	if returned.Status != "ok" || returned.Revision <= gone.Revision {
		t.Fatalf("reappeared after tombstone prune = %+v, want revision > %d", returned, gone.Revision)
	}
}

func TestNavigationLocationAliasAdvancesUnderFloorWhenRootChanges(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	total := maxNavigationAbsentLocations + 5
	rows := make([]hubcore.TreeNode, total)
	prunedID := fmt.Sprintf("01FLOOREPHEM%014d", 0)
	for i := range total {
		rows[i] = aliasNode(fmt.Sprintf("01FLOOREPHEM%014d", i), "initial", now)
	}
	parents := aliasParents{aliasSubID: aliasRootID}
	service, source := aliasService(t, parents, rows...)
	aliasRefresh(t, service)

	// Remove all ephemeral rows and introduce a fresh root at revision 1 while
	// absentLocationFloor has been raised above 1 by tombstone compaction.
	aliasSetRows(source, aliasNode(aliasRootID, "v1", now))
	aliasRefresh(t, service)

	service.mu.Lock()
	floor := service.absentLocationFloor
	aliasFloorBefore := service.aliasServedFloor
	rootRev := service.resources[navigationResourceKey{Kind: navigationResourceLocation, ID: "local:" + aliasRootID}].Revision
	service.mu.Unlock()
	if floor < rootRev {
		t.Fatalf("precondition failed: absentLocationFloor=%d, want >= rootRev=%d", floor, rootRev)
	}
	if aliasFloorBefore != 0 {
		t.Fatalf("tombstone compaction bumped aliasServedFloor=%d, want 0", aliasFloorBefore)
	}

	first := aliasRead(t, service, aliasSubID, nil)
	if first.Status != "ok" || first.Revision <= floor {
		t.Fatalf("first alias read = %+v, want ok with revision > floor %d", first, floor)
	}

	// Reading >maxNavigationAliasServed pruned/unknown location IDs must not
	// populate aliasServed, raise aliasServedFloor, or break not_modified.
	for i := range maxNavigationAliasServed + 5 {
		gone := aliasRead(t, service, fmt.Sprintf("01UNKNOWN%017d", i), nil)
		if gone.Status != "gone" || gone.Revision != floor {
			t.Fatalf("unknown read %d = %+v, want gone at absentLocationFloor %d", i, gone, floor)
		}
	}
	service.mu.Lock()
	servedLen := len(service.aliasServed)
	aliasFloorAfter := service.aliasServedFloor
	service.mu.Unlock()
	if servedLen != 1 {
		t.Fatalf("aliasServed grew to %d entries on unknown/pruned reads, want 1", servedLen)
	}
	if aliasFloorAfter != 0 {
		t.Fatalf("unknown/pruned reads bumped aliasServedFloor=%d, want 0", aliasFloorAfter)
	}

	// Unchanged root remains not_modified even after unknown/pruned reads.
	unchanged := aliasRead(t, service, aliasSubID, aliasBase(first))
	if unchanged.Status != "not_modified" || unchanged.Revision != first.Revision {
		t.Fatalf("unchanged alias read = %+v, want not_modified at %d", unchanged, first.Revision)
	}

	// Updating the root (still below absentLocationFloor) must advance the alias
	// revision instead of returning not_modified.
	aliasSetRows(source, aliasNode(aliasRootID, "v2", now))
	aliasRefresh(t, service)
	updated := aliasRead(t, service, aliasSubID, aliasBase(first))
	if updated.Status != "ok" || updated.Revision <= first.Revision {
		t.Fatalf("updated alias read = %+v, want ok with revision > %d", updated, first.Revision)
	}

	// Reappearing a pruned location starts strictly above absentLocationFloor.
	aliasSetRows(source, aliasNode(aliasRootID, "v2", now), aliasNode(prunedID, "returned", now))
	aliasRefresh(t, service)
	reappeared := aliasRead(t, service, prunedID, nil)
	if reappeared.Status != "ok" || reappeared.Revision <= floor {
		t.Fatalf("reappeared pruned location = %+v, want ok with revision > %d", reappeared, floor)
	}
}

func TestNavigationLocationCurrentSessionUsesStableWorkspaceRow(t *testing.T) {
	for _, crashed := range []bool{false, true} {
		t.Run(fmt.Sprintf("crashed=%t", crashed), func(t *testing.T) {
			stable, current, child := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
			past := hubcore.NewPastIndex("")
			past.SeedForTest([]schema.SessionMeta{
				{ID: current, ProfileID: "local", UpdatedAt: time.Now().UTC()},
				{ID: child, ProfileID: "local", IsSubagent: true, ParentSessionID: current},
			})
			entry := liveActivityEntry(1, current, appwire.ThreadStatusActive, nil)
			entry.SourceID = "local"
			entry.WorkspaceRef = "local:" + stable
			entry.Crashed = crashed
			web := NewWebServer(hubcore.WebConfig{Past: past, Roster: hubcore.NewRosterWithEntries(entry)})
			t.Cleanup(func() { _ = web.appRPC.Shutdown(context.Background()) })
			root := remoteLocationData(t, remoteLocationRead(t, web, "local:"+stable, nil))
			if root.Session.SessionID != stable || !root.TopLevel {
				t.Fatalf("stable workspace row = %+v", root)
			}
			location := remoteLocationData(t, remoteLocationRead(t, web, "local:"+current, nil))
			if location.Ref != "local:"+current || !location.TopLevel || location.TopLevelRef != root.Ref || location.Session.Kind != "session" || location.Session.SessionID != current {
				t.Fatalf("current identity alias = %+v, stable row = %+v", location, root)
			}
			nested := remoteLocationData(t, remoteLocationRead(t, web, "local:"+child, nil))
			if nested.TopLevel || nested.TopLevelRef != root.Ref || nested.Session.Kind != "subagent" {
				t.Fatalf("child of resumed identity = %+v", nested)
			}
			if gone := remoteLocationRead(t, web, "remote:"+current, nil); gone.Status != "gone" {
				t.Fatalf("remote alias borrowed local workspace row: %+v", gone)
			}
		})
	}
}

func TestNavigationLocationRosterResumeRefresh(t *testing.T) {
	stable, current := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	runDir := t.TempDir()
	entry := rendezvous.Entry{
		PID: 4242, SourceID: appwire.LocalSourceID, SessionID: current, ThreadID: current,
		WorkspaceRef: "local:" + stable, StartedAt: time.Now(),
	}
	writeRendezvous(t, runDir, entry)
	var crashed atomic.Bool
	roster := hubcore.NewRoster(runDir, forceStopProberFunc(func(e rendezvous.Entry) hubcore.ProbeResult {
		return hubcore.ProbeResult{OK: !crashed.Load(), SessionID: e.SessionID, Status: appwire.ThreadStatusIdle}
	})).SetProcessIdentity(func(rendezvous.Entry) hubcore.ProcessIdentity { return hubcore.ProcessNotOwner })
	refresh := func() {
		t.Helper()
		if err := roster.RefreshAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	past := hubcore.NewPastIndex("")
	past.SeedForTest([]schema.SessionMeta{{ID: current, ProfileID: "local", UpdatedAt: time.Now()}})
	inputs := &hubcore.InputsVersion{}
	config := hubcore.WebConfig{Past: past, Roster: roster, Inputs: inputs}
	// Two hubs observe this same roster.
	webs := []*WebServer{NewWebServer(config), NewWebServer(config)}
	// main.go wires this publication hook before starting the roster watcher.
	roster.SetOnChange(func() {
		inputs.Bump()
		for _, web := range webs {
			web.navigation.Invalidate(navigationChangeHint{})
		}
	})
	for _, web := range webs {
		t.Cleanup(func() { _ = web.appRPC.Shutdown(context.Background()) })
	}
	assertRoster := func(wantCrashed bool, wantRow string) {
		t.Helper()
		rows := roster.Snapshot().Live
		if len(rows) != 1 || rows[0].SessionID != current || rows[0].Crashed != wantCrashed || rows[0].WorkspaceRef != wantRow {
			t.Fatalf("roster = %+v, want current=%s crashed=%t row=%s", rows, current, wantCrashed, wantRow)
		}
	}
	assertLocation := func(web *WebServer, wantRow string) appwire.NavigationReadResponse {
		t.Helper()
		response := remoteLocationRead(t, web, "local:"+current, nil)
		location := remoteLocationData(t, response)
		if location.Ref != "local:"+current || !location.TopLevel || location.TopLevelRef != wantRow {
			t.Fatalf("location = %+v, want current identity at %s", location, wantRow)
		}
		return response
	}
	assertRoster(false, "local:"+stable)
	for _, web := range webs {
		assertLocation(web, "local:"+stable)
	}
	crashed.Store(true)
	refresh()
	assertRoster(true, "local:"+stable)
	before := make([]appwire.NavigationReadResponse, len(webs))
	for i, web := range webs {
		before[i] = assertLocation(web, "local:"+stable)
	}
	beforeInputs := inputs.Load()

	// An explicit resume replaces the crashed daemon with the same current
	// session, now registered under its own workspace rather than the old row.
	if err := rendezvous.RemoveIfOwned(runDir, entry); err != nil {
		t.Fatal(err)
	}
	entry.PID++
	entry.WorkspaceRef = "local:" + current
	writeRendezvous(t, runDir, entry)
	crashed.Store(false)
	refresh()
	assertRoster(false, "local:"+current)
	if inputs.Load() <= beforeInputs {
		t.Fatal("resume did not publish a roster input change")
	}
	for i, web := range webs {
		after := remoteLocationRead(t, web, "local:"+current, aliasBase(before[i]))
		if after.Status != "ok" || after.GenerationID != before[i].GenerationID || after.Revision <= before[i].Revision {
			t.Fatalf("resume response = %+v, want same generation and revision after %d", after, before[i].Revision)
		}
		assertLocation(web, "local:"+current)
		if gone := remoteLocationRead(t, web, "remote:"+current, nil); gone.Status != "gone" {
			t.Fatalf("foreign ref borrowed local resumed row: %+v", gone)
		}
	}
}

// Both hubs use their real navigation source and RPC handlers. Only persisted
// session inputs are seeded; no source or alias resolver is replaced.
type remoteLocationFixture struct {
	controller, remote  *WebServer
	source              *appsource.RemoteHubSource
	client              *appwire.Client
	wire                *remoteLocationTransport
	attached            atomic.Bool
	root, child, nested string
	stateDir            string
}

// The gate is at the network boundary; both navigation handlers stay real.
type remoteLocationTransport struct {
	appwire.Transport
	calls      atomic.Int32
	beforeRead func(context.Context) error
}

func (w *remoteLocationTransport) Send(ctx context.Context, message appwire.Message) error {
	if message.Request != nil && message.Request.Method == appwire.MethodEvenerNavigationRead {
		w.calls.Add(1)
		if w.beforeRead != nil {
			if err := w.beforeRead(ctx); err != nil {
				return err
			}
		}
	}
	return w.Transport.Send(ctx, message)
}

func newRemoteLocationFixture(t *testing.T, entries ...hubcore.LiveEntry) *remoteLocationFixture {
	t.Helper()
	stateRoot := t.TempDir()
	stateDir := hubtest.ProjectDir(t, filepath.Join(stateRoot, "projects"), "navigation")
	root, child, nested := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	now := time.Now().UTC()
	for _, meta := range []schema.SessionMeta{
		{ID: root, ProfileID: "local"},
		{ID: child, ProfileID: "local", IsSubagent: true, ParentSessionID: root},
		{ID: nested, ProfileID: "local", IsSubagent: true, ParentSessionID: child},
	} {
		meta.CreatedAt, meta.UpdatedAt = now, now
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(stateRoot, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	remote := NewWebServer(hubcore.WebConfig{HubAddr: server.Listener.Addr().String(), HubStateRoot: stateRoot, Past: past, Roster: hubcore.NewRosterWithEntries(entries...)})
	server.Config.Handler = remote.Handler()
	server.Start()
	t.Cleanup(server.Close)
	transport, err := appwire.DialWebSocket(t.Context(), "ws"+server.URL[len("http"):]+"/rpc", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	wire := &remoteLocationTransport{Transport: transport}
	client := appwire.NewClient(wire)
	client.Start(t.Context())
	t.Cleanup(func() { _ = client.Close() })
	mustInitializeHubClient(t, client)
	fixture := &remoteLocationFixture{remote: remote, client: client, wire: wire, root: root, child: child, nested: nested, stateDir: stateDir}
	fixture.attached.Store(true)
	source := appsource.NewRemoteHubSource("remote", nil, nil)
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) {
		return client, fixture.attached.Load()
	})
	controller := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex(""), RemoteThreadCache: &hubcore.RemoteThreadCache{}})
	t.Cleanup(func() {
		_ = controller.appRPC.Shutdown(context.Background())
		_ = remote.appRPC.Shutdown(context.Background())
	})
	controller.sources.Add(source)
	fixture.controller, fixture.source = controller, source
	fixture.refresh(t)
	return fixture
}

func (f *remoteLocationFixture) refresh(t *testing.T) {
	t.Helper()
	listed, err := f.source.ListThreads(t.Context(), appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil {
		t.Fatal(err)
	}
	f.controller.cfg.RemoteThreadCache.Store(hubcore.RemoteThreadSnapshot{Threads: listed.Data}, nil)
	for _, web := range []*WebServer{f.remote, f.controller} {
		if _, err := web.navigation.Refresh(t.Context(), navigationChangeHint{}); err != nil {
			t.Fatal(err)
		}
	}
}

func remoteLocationRead(t *testing.T, web *WebServer, ref string, base *appwire.NavigationReadBase) appwire.NavigationReadResponse {
	t.Helper()
	read, err := web.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceLocation, ID: ref}, base)
	if err != nil {
		t.Fatal(err)
	}
	return read.Response
}

func remoteLocationData(t *testing.T, response appwire.NavigationReadResponse) hubapi.NavigationSessionLocation {
	t.Helper()
	if response.Status != "ok" || response.Representation != appwire.NavigationRepresentationSnapshot {
		t.Fatalf("location response = %+v, want full successful location", response)
	}
	var snapshot hubapi.NavigationSnapshot
	if err := json.Unmarshal(response.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	var location hubapi.NavigationSessionLocation
	if err := json.Unmarshal(snapshot.Metadata, &location); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Entities) != 1 {
		t.Fatalf("location has %d entities, want one session", len(snapshot.Entities))
	}
	if err := json.Unmarshal(snapshot.Entities[0].Value, &location.Session); err != nil {
		t.Fatal(err)
	}
	return location
}

func TestNavigationLocationRemoteChild(t *testing.T) {
	f := newRemoteLocationFixture(t)
	rootRef := "remote:" + f.root
	initialCalls := f.wire.calls.Load()
	root := remoteLocationData(t, remoteLocationRead(t, f.controller, rootRef, nil))
	if f.wire.calls.Load() != initialCalls {
		t.Fatal("indexed root location performed a source read")
	}
	for _, id := range []string{f.child, f.nested} {
		ref := "remote:" + id
		read, err := f.source.ReadThread(t.Context(), appwire.ThreadReadParams{Ref: ref})
		if err != nil || read.Thread.Evener.Ref != ref || read.Thread.Evener.Kind != "subagent" {
			t.Fatalf("real remote child read = %+v, %v", read, err)
		}
		if _, indexed := f.controller.navigation.core.projection.locations[ref]; indexed {
			t.Fatal("fixture child unexpectedly present in root-only navigation index")
		}
		before := f.wire.calls.Load()
		location := remoteLocationData(t, remoteLocationRead(t, f.controller, ref, nil))
		if calls := f.wire.calls.Load() - before; calls != 1 {
			t.Fatalf("location used %d source calls, want one irrespective of ancestry depth", calls)
		}
		if location.Ref != ref || location.TopLevel || location.TopLevelRef != rootRef || location.ProjectKey != root.ProjectKey || location.Tier != root.Tier {
			t.Fatalf("remote child placement = %+v, root = %+v", location, root)
		}
		if location.Session.Ref != ref || location.Session.SessionID != id || location.Session.Kind != "subagent" || location.Session.HostID != "remote" {
			t.Fatalf("remote child identity = %+v", location.Session)
		}
	}
}

func (f *remoteLocationFixture) save(t *testing.T, meta schema.SessionMeta) {
	t.Helper()
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Now().UTC()
		meta.UpdatedAt = meta.CreatedAt
	}
	if err := schema.SaveSessionMeta(f.stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := f.remote.cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.remote.navigation.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
}

func TestNavigationLocationRemoteFreshChildAndForkRefresh(t *testing.T) {
	f := newRemoteLocationFixture(t)
	fresh := hubtest.SessionID(t)
	// The child is created after the controller's remote list snapshot. A
	// successful location must consult the host, not assume that cache has it.
	f.save(t, schema.SessionMeta{ID: fresh, ProfileID: "local", IsSubagent: true, ParentSessionID: f.nested})
	ref := "remote:" + fresh
	before := remoteLocationRead(t, f.controller, ref, nil)
	if got := remoteLocationData(t, before); got.TopLevelRef != "remote:"+f.root {
		t.Fatalf("fresh descendant = %+v", got)
	}
	if same := remoteLocationRead(t, f.controller, ref, aliasBase(before)); same.Status != "not_modified" {
		t.Fatalf("unchanged child = %+v", same)
	}

	// A fork continuation replaces the original's top-level row. Its existing
	// child and grandchild now route through the original to the continuation.
	entry, ok := f.remote.cfg.Past.FindIndexed(f.root)
	if !ok {
		t.Fatal("root missing")
	}
	row := entry.Row()
	row.ForkLabel = "original"
	f.save(t, row.Meta())
	continuation := hubtest.SessionID(t)
	f.save(t, schema.SessionMeta{ID: continuation, ProfileID: "local", ParentSessionID: f.root})
	f.refresh(t)
	changed := remoteLocationRead(t, f.controller, ref, aliasBase(before))
	if changed.Status != "ok" || changed.Revision <= before.Revision {
		t.Fatalf("fork placement revision = %+v, before = %+v", changed, before)
	}
	got := remoteLocationData(t, remoteLocationRead(t, f.controller, ref, nil))
	if got.TopLevelRef != "remote:"+continuation || got.Session.Kind != "subagent" {
		t.Fatalf("mixed child/fork ancestry = %+v", got)
	}
	ancestor, kind, err := f.controller.navigationSubagentParent(t.Context(), "remote:"+f.root)
	if err != nil || ancestor != "remote:"+continuation || kind != "fork" {
		t.Fatalf("fork alias hop = %s, %s, %v", ancestor, kind, err)
	}
}

// An already indexed fork original must keep its placement beneath the
// continuation that superseded it. This is the remote list-to-location path:
// the original is present in the controller's snapshot, so it never reaches the
// missing-location alias resolver that repairs a fresh descendant's ancestry.
func TestNavigationLocationRemoteIndexedForkOriginal(t *testing.T) {
	f := newRemoteLocationFixture(t)
	original, continuation := hubtest.SessionID(t), hubtest.SessionID(t)
	f.save(t, schema.SessionMeta{ID: original, ProfileID: "local", ForkLabel: "original"})
	f.save(t, schema.SessionMeta{ID: continuation, ProfileID: "local", ParentSessionID: original})
	f.refresh(t)

	location := remoteLocationData(t, remoteLocationRead(t, f.controller, "remote:"+original, nil))
	if location.Ref != "remote:"+original || location.TopLevel || location.TopLevelRef != "remote:"+continuation || location.Session.Kind != "fork" {
		t.Fatalf("fork original location = %+v, session = %+v", location, location.Session)
	}
}

// The active continuation is usually a live row, so the persisted lineage must
// reach the live wire row too, not only a past-only projection.
func TestNavigationLocationRemoteLiveForkOriginal(t *testing.T) {
	original, continuation := hubtest.SessionID(t), hubtest.SessionID(t)
	live := liveActivityEntry(1, continuation, appwire.ThreadStatusActive, nil)
	live.SourceID = "local"
	live.Endpoint = "ws://127.0.0.1:1/rpc"
	live.Protocol = appwire.ProtocolVersion
	f := newRemoteLocationFixture(t, live)
	f.save(t, schema.SessionMeta{ID: original, ProfileID: "local", ForkLabel: "original"})
	f.save(t, schema.SessionMeta{ID: continuation, ProfileID: "local", ParentSessionID: original})
	f.refresh(t)

	location := remoteLocationData(t, remoteLocationRead(t, f.controller, "remote:"+original, nil))
	if location.Ref != "remote:"+original || location.TopLevel || location.TopLevelRef != "remote:"+continuation || location.Session.Kind != "fork" {
		t.Fatalf("live fork original location = %+v, session = %+v", location, location.Session)
	}
}

func TestNavigationLocationRemoteSourceIsolationAndAbsence(t *testing.T) {
	f := newRemoteLocationFixture(t)
	// The same IDs exist here under a different local root. Remote resolution
	// may never borrow that lineage, including after the host is removed.
	localRoot := hubtest.SessionID(t)
	f.controller.cfg.Past.SeedForTest([]schema.SessionMeta{
		{ID: localRoot, ProfileID: "local"},
		{ID: f.child, ProfileID: "local", IsSubagent: true, ParentSessionID: localRoot},
	})
	f.refresh(t)
	ref := "remote:" + f.child
	before := remoteLocationRead(t, f.controller, ref, nil)
	if got := remoteLocationData(t, before); got.TopLevelRef != "remote:"+f.root {
		t.Fatalf("remote lineage borrowed local identity: %+v", got)
	}
	for _, missing := range []string{"remote:" + hubtest.SessionID(t), "absent:" + f.child} {
		if got := remoteLocationRead(t, f.controller, missing, nil); got.Status != "gone" {
			t.Fatalf("unknown location %s = %+v", missing, got)
		}
	}

	// Remove only this fixture's persisted metadata, then rebuild its real
	// source index. The controller still holds the old list, not an authority
	// for this child's continued existence.
	if err := os.Remove(filepath.Join(f.stateDir, "sessions", f.child+".meta.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.remote.cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.remote.navigation.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
	gone := remoteLocationRead(t, f.controller, ref, aliasBase(before))
	if gone.Status != "gone" || gone.Revision <= before.Revision {
		t.Fatalf("deleted child = %+v, before = %+v", gone, before)
	}
	if same := remoteLocationRead(t, f.controller, ref, aliasBase(gone)); same.Status != "not_modified" {
		t.Fatalf("stable deletion = %+v", same)
	}
	f.controller.sources.Remove("remote")
	if got := remoteLocationRead(t, f.controller, "remote:"+f.nested, nil); got.Status != "gone" {
		t.Fatalf("removed source = %+v", got)
	}
}

func TestNavigationLocationRemoteUnavailableRecovers(t *testing.T) {
	f := newRemoteLocationFixture(t)
	ref := "remote:" + f.child
	before := remoteLocationRead(t, f.controller, ref, nil)
	f.attached.Store(false)
	result, err := f.controller.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceLocation, ID: ref}, aliasBase(before))
	var unavailable navigationAvailabilityError
	if !errors.As(err, &unavailable) || result.Response.Status != "" {
		t.Fatalf("unattached source = %+v, %v, want unavailable, not gone", result, err)
	}
	f.attached.Store(true)
	if got := remoteLocationRead(t, f.controller, ref, aliasBase(before)); got.Status != "not_modified" {
		t.Fatalf("reattached unchanged source = %+v", got)
	}
}

func TestNavigationLocationRemoteReadFencesSourceReplacement(t *testing.T) {
	f := newRemoteLocationFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	f.wire.beforeRead = func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, err := f.controller.navigation.readV3(ctx, navigationResourceKey{Kind: navigationResourceLocation, ID: "remote:" + f.child}, nil)
		done <- err
	}()
	<-entered
	// The source call must not hold the navigation lock: an indexed root can
	// still be read while the child's network operation is parked.
	remoteLocationData(t, remoteLocationRead(t, f.controller, "remote:"+f.root, nil))
	replacement := appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) { return f.client, nil })
	f.controller.sources.Add(replacement)
	close(release)
	var unavailable navigationAvailabilityError
	if err := <-done; !errors.As(err, &unavailable) {
		t.Fatalf("replaced source read = %v, want unavailable", err)
	}
	f.wire.beforeRead = nil
	remoteLocationData(t, remoteLocationRead(t, f.controller, "remote:"+f.child, nil))
}

func TestNavigationLocationRemoteReadCancellation(t *testing.T) {
	f := newRemoteLocationFixture(t)
	entered := make(chan struct{})
	f.wire.beforeRead = func(ctx context.Context) error {
		if _, bounded := ctx.Deadline(); !bounded {
			t.Error("remote location read has no deadline")
		}
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.controller.navigation.readV3(ctx, navigationResourceKey{Kind: navigationResourceLocation, ID: "remote:" + f.child}, nil)
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled source read = %v", err)
	}
}

func TestNavigationLocationRemoteCurrentSessionUsesStableWorkspaceRow(t *testing.T) {
	stable, current, child := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	entry := liveActivityEntry(1, current, appwire.ThreadStatusActive, nil)
	entry.SourceID = "local"
	entry.WorkspaceRef = "local:" + stable
	entry.Crashed = true
	f := newRemoteLocationFixture(t, entry)
	f.save(t, schema.SessionMeta{ID: stable, ProfileID: "local"})
	f.refresh(t)
	// The controller retains the real pre-resume list while the source has
	// already catalogued the new identity and its child.
	f.save(t, schema.SessionMeta{ID: current, ProfileID: "local"})
	f.save(t, schema.SessionMeta{ID: child, ProfileID: "local", IsSubagent: true, ParentSessionID: current})
	location := remoteLocationData(t, remoteLocationRead(t, f.controller, "remote:"+current, nil))
	if !location.TopLevel || location.TopLevelRef != "remote:"+stable || location.Session.Kind != "session" || location.Session.HostID != "remote" || location.Session.SessionID != current {
		t.Fatalf("remote resumed identity = %+v, session = %+v", location, location.Session)
	}
	nested := remoteLocationData(t, remoteLocationRead(t, f.controller, "remote:"+child, nil))
	if nested.TopLevel || nested.TopLevelRef != "remote:"+stable || nested.Session.Kind != "subagent" {
		t.Fatalf("remote child of resumed identity = %+v", nested)
	}
}

func TestNavigationLocationRemoteWaitsForRootSnapshot(t *testing.T) {
	f := newRemoteLocationFixture(t)
	root := hubtest.SessionID(t)
	f.save(t, schema.SessionMeta{ID: root, ProfileID: "local"})
	f.save(t, schema.SessionMeta{ID: f.child, ProfileID: "local", IsSubagent: true, ParentSessionID: root})
	ref := "remote:" + f.child
	before := f.wire.calls.Load()
	result, err := f.controller.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceLocation, ID: ref}, nil)
	var unavailable navigationAvailabilityError
	if !errors.As(err, &unavailable) || result.Response.Status != "" {
		t.Fatalf("root absent from controller snapshot = %+v, %v, want unavailable, not gone", result, err)
	}
	if calls := f.wire.calls.Load() - before; calls != 1 {
		t.Fatalf("location used %d source calls, want one", calls)
	}
	result, err = f.controller.navigation.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceLocation, ID: "remote:" + root}, nil)
	if !errors.As(err, &unavailable) || result.Response.Status != "" {
		t.Fatalf("new root absent from controller snapshot = %+v, %v, want unavailable, not gone", result, err)
	}
	f.refresh(t)
	location := remoteLocationData(t, remoteLocationRead(t, f.controller, ref, nil))
	if location.TopLevelRef != "remote:"+root {
		t.Fatalf("refreshed root location = %+v", location)
	}
}

func testNavigationVersion(revision uint64) appwire.NavigationReadBase {
	return appwire.NavigationReadBase{GenerationID: "g", Revision: revision, ETag: fmt.Sprintf("tag-%d", revision)}
}

func testNavigationSnapshot(t *testing.T, key navigationResourceKey, revision uint64, children map[string][]string) hubapi.NavigationSnapshot {
	t.Helper()
	rows := func(ids []string) hubapi.NavigationArray[hubapi.NavigationSessionSummary] {
		out := make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], 0, len(ids))
		for _, id := range ids {
			out = append(out, navigationSchemaSession("local:"+id, id))
		}
		return out
	}
	object := hubapi.NavigationProjectResource{GenerationID: "g", Revision: revision, Key: key.ProjectKey, Current: hubapi.NavigationTier{Sessions: rows(children["current"])}, Recent: hubapi.NavigationTier{Sessions: rows(children["recent"])}}
	snapshot, err := normalizeNavigationResource(key, object)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot

}

func TestNavigationDeltaMovesSessionBetweenBothTiers(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p"}
	base := testNavigationSnapshot(t, key, 1, map[string][]string{"current": {"s1", "s2"}, "recent": {"s3"}})
	current := testNavigationSnapshot(t, key, 2, map[string][]string{"current": {"s2"}, "recent": {"s1", "s3"}})
	delta, err := diffNavigationSnapshots(
		key,
		testNavigationVersion(1),
		testNavigationVersion(2),
		base,
		current,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.UpsertedContainers) != 2 {
		t.Fatalf("upserted containers=%d, want 2", len(delta.UpsertedContainers))
	}
}

func TestNavigationDeltaEqualRecordsWithoutCountersProduceNoUpsert(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p"}
	base := testNavigationSnapshot(t, key, 1, map[string][]string{"current": {"same", "child"}})
	current := testNavigationSnapshot(t, key, 2, map[string][]string{"current": {"same", "child"}})
	delta, err := diffNavigationSnapshots(
		key,
		testNavigationVersion(1),
		testNavigationVersion(2),
		base,
		current,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.UpsertedEntities) != 0 || len(delta.UpsertedContainers) != 0 {
		t.Fatalf("equal semantic records produced upserts: entities=%+v containers=%+v", delta.UpsertedEntities, delta.UpsertedContainers)
	}
}

func TestNavigationDeltaReconstructsResourcesWithoutEntities(t *testing.T) {
	sectionKey := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	cases := []struct {
		name    string
		key     navigationResourceKey
		base    any
		current any
	}{
		{
			name:    "manifest",
			key:     navigationResourceKey{Kind: navigationResourceManifest},
			base:    hubapi.NavigationManifest{GenerationID: "g", Revision: 1},
			current: hubapi.NavigationManifest{GenerationID: "g", Revision: 2, Sections: hubapi.NavigationSections{Live: hubapi.NavigationResourceDescriptor{Count: 1}}},
		},
		{
			name: "section emptied",
			key:  sectionKey,
			base: hubapi.NavigationSectionResource{GenerationID: "g", Revision: 1, Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{
				navigationSchemaSession("local:s1", "s1"),
			}},
			current: hubapi.NavigationSectionResource{GenerationID: "g", Revision: 2},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := normalizeNavigationResource(tc.key, tc.base)
			if err != nil {
				t.Fatal(err)
			}
			current, err := normalizeNavigationResource(tc.key, tc.current)
			if err != nil {
				t.Fatal(err)
			}
			if len(current.Entities) != 0 {
				t.Fatalf("test setup: current snapshot has %d entities, want an entity-less resource", len(current.Entities))
			}
			baseVersion := testNavigationVersion(1)
			currentVersion := testNavigationVersion(2)
			history := newNavigationHistory(4, 1<<20)
			if err := history.Remember(tc.key, baseVersion, &base); err != nil {
				t.Fatal(err)
			}
			retained, ok := history.Lookup(tc.key, baseVersion)
			if !ok {
				t.Fatal("base snapshot was not retained")
			}
			delta, err := diffNavigationSnapshots(tc.key, baseVersion, currentVersion, retained, current)
			if err != nil {
				t.Fatalf("diff entity-less current snapshot: %v", err)
			}
			if len(delta.UpsertedEntities) != 0 || len(delta.RemovedEntityKeys) != len(base.Entities) {
				t.Fatalf("delta = %+v, want removals only for %d base entities", delta, len(base.Entities))
			}
		})
	}
}

func TestNavigationDeltaEmptyPinCatalog(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourcePinCatalog, Limit: 50}
	version := func(revision uint64) appwire.NavigationReadBase {
		return appwire.NavigationReadBase{GenerationID: "g", Revision: revision, ETag: fmt.Sprintf("catalog-%d", revision)}
	}
	catalog := func(revision uint64, populated bool) hubapi.NavigationSnapshot {
		t.Helper()
		value := hubapi.NavigationPinSectionCatalog{GenerationID: "g", Revision: revision}
		if populated {
			value.PinSections = hubapi.NavigationArray[hubapi.NavigationPinSectionDescriptor]{{ID: "focus", Name: "Focus", Count: 1}}
		}
		snapshot, err := normalizeNavigationResource(key, value)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	for _, tc := range []struct {
		name      string
		populated bool
	}{
		{"remove final section", true}, {"metadata-only empty catalog", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, current := catalog(1, tc.populated), catalog(2, false)
			delta, err := diffNavigationSnapshots(key, version(1), version(2), base, current)
			if err != nil {
				t.Fatal(err)
			}
			applied, err := applyNavigationDelta(base, delta)
			if err != nil {
				t.Fatal(err)
			}
			if len(applied.Entities) != 0 || len(applied.Containers) != 1 {
				t.Fatalf("empty catalog has %d entities and %d containers", len(applied.Entities), len(applied.Containers))
			}
			root := applied.Containers[0]
			if root.Owner.Kind != "resource_root" || root.Owner.Slot != "pin_sections" || len(root.Children) != 0 {
				t.Fatalf("empty catalog root = %+v", root)
			}
			var metadata navigationPagedMetadata
			if err := json.Unmarshal(applied.Metadata, &metadata); err != nil {
				t.Fatal(err)
			}
			if metadata.Revision != 2 {
				t.Fatalf("metadata revision = %d, want 2", metadata.Revision)
			}
		})
	}
}
