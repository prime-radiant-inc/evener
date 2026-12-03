package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/internal/appserver"
)

func TestHubNavigationReadRejectsV1Params(t *testing.T) {
	service := newNavigationReadTestService(t)
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, service)
	for _, raw := range []string{
		`{"resource":"manifest"}`,
		`{"resource":"manifest","representationVersion":1}`,
		`{"resource":"manifest","representationVersion":3,"etag":"abc"}`,
		`{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":1,"etag":"e"},"etag":"abc"}`,
	} {
		_, err := dispatchNavigationReadRaw(t, server, raw)
		assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
	}
}

func TestHubNavigationReadServesEveryResourceFamily(t *testing.T) {
	service := newNavigationReadTestService(t)
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, service)

	tests := []struct {
		name         string
		params       appwire.NavigationReadParams
		wantEntities int
	}{
		{
			name:   "manifest",
			params: appwire.NavigationReadParams{Resource: "manifest"},
		},
		{
			name:         "live section",
			params:       appwire.NavigationReadParams{Resource: "section", Section: "live"},
			wantEntities: 1,
		},
		{
			name:   "needs you section",
			params: appwire.NavigationReadParams{Resource: "section", Section: "needs_you"},
		},
		{
			name:         "pin catalog",
			params:       appwire.NavigationReadParams{Resource: "pin_catalog"},
			wantEntities: 1,
		},
		{
			name:         "pin section",
			params:       appwire.NavigationReadParams{Resource: "pin_section", SectionID: "pin-a"},
			wantEntities: 1,
		},
		{
			name:         "projects catalog",
			params:       appwire.NavigationReadParams{Resource: "catalog", Catalog: "projects"},
			wantEntities: 1,
		},
		{
			name:   "archived projects catalog",
			params: appwire.NavigationReadParams{Resource: "catalog", Catalog: "archived_projects"},
		},
		{
			name:   "test runs catalog",
			params: appwire.NavigationReadParams{Resource: "catalog", Catalog: "test_runs"},
		},
		{
			name:         "project",
			params:       appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1"},
			wantEntities: 2,
		},
		{
			name:         "project page",
			params:       appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "current"},
			wantEntities: 1,
		},
		{
			name:         "project recent activity",
			params:       appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1", SortKey: "lastActivity"},
			wantEntities: 2,
		},
		{
			name: "project page recent activity",
			params: appwire.NavigationReadParams{
				Resource: "project_page", ProjectKey: "p1", Tier: "current", SortKey: "lastActivity",
			},
			wantEntities: 1,
		},
		{
			name:         "location",
			params:       appwire.NavigationReadParams{Resource: "location", Ref: navigationTestSessionID},
			wantEntities: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := dispatchNavigationRead(t, server, tt.params)
			if response.Status != "ok" {
				t.Fatalf("status = %q, want ok", response.Status)
			}
			if response.Representation != appwire.NavigationRepresentationSnapshot {
				t.Fatalf("representation = %q, want snapshot", response.Representation)
			}
			if response.GenerationID == "" || response.Revision == 0 || response.ETag == "" {
				t.Fatalf("missing response envelope: %+v", response)
			}
			if response.Base != nil {
				t.Fatalf("snapshot base = %+v, want nil", response.Base)
			}
			var snapshot hubapi.NavigationSnapshot
			if err := json.Unmarshal(response.Data, &snapshot); err != nil {
				t.Fatalf("decode snapshot: %v", err)
			}
			if len(snapshot.Entities) != tt.wantEntities {
				t.Fatalf("entities = %d, want %d: %s", len(snapshot.Entities), tt.wantEntities, response.Data)
			}
			if len(snapshot.Containers) == 0 {
				t.Fatalf("snapshot has no containers: %s", response.Data)
			}
		})
	}
}

func TestHubNavigationReadPageDefaultsAndCaps(t *testing.T) {
	zero := uint32(0)
	tests := []struct {
		name   string
		params appwire.NavigationReadParams
		want   navigationResourceKey
	}{
		{
			name:   "section defaults",
			params: appwire.NavigationReadParams{Resource: "section", Section: "live"},
			want:   navigationResourceKey{Kind: navigationResourceLive, Limit: maxNavigationSectionRows},
		},
		{
			name:   "section explicit zero offset",
			params: appwire.NavigationReadParams{Resource: "section", Section: "live", Offset: &zero},
			want:   navigationResourceKey{Kind: navigationResourceLive, Limit: maxNavigationSectionRows},
		},
		{
			name:   "pin catalog defaults",
			params: appwire.NavigationReadParams{Resource: "pin_catalog"},
			want:   navigationResourceKey{Kind: navigationResourcePinCatalog, Limit: maxNavigationCatalogRows},
		},
		{
			name:   "catalog explicit bounded limit",
			params: appwire.NavigationReadParams{Resource: "catalog", Catalog: "projects", Limit: uint32Pointer(7)},
			want:   navigationResourceKey{Kind: navigationResourceProjects, Limit: 7},
		},
		{
			name:   "project page defaults",
			params: appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "recent"},
			want:   navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "p1", Tier: "recent", Limit: maxNavigationSectionRows},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := navigationReadKey(tt.params)
			if err != nil {
				t.Fatalf("navigationReadKey: %v", err)
			}
			if got != tt.want {
				t.Fatalf("key = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestHubNavigationReadNormalizesPagingAndRejectsInvalidCombinations(t *testing.T) {
	service := newNavigationReadTestService(t)
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, service)

	zero := uint32(0)
	valid := []struct {
		name   string
		params appwire.NavigationReadParams
	}{
		{
			name:   "explicit zero offset",
			params: appwire.NavigationReadParams{Resource: "section", Section: "live", Offset: &zero},
		},
		{
			name:   "explicit zero offset and default limit",
			params: appwire.NavigationReadParams{Resource: "catalog", Catalog: "projects", Offset: &zero},
		},
		{
			name: "explicit bounded limit",
			params: appwire.NavigationReadParams{
				Resource: "project_page", ProjectKey: "p1", Tier: "recent", Limit: uint32Pointer(7),
			},
		},
	}
	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			response := dispatchNavigationRead(t, server, tt.params)
			if response.Status != "ok" {
				t.Fatalf("status = %q, want ok", response.Status)
			}
		})
	}

	invalid := []struct {
		name   string
		params appwire.NavigationReadParams
	}{
		{
			name:   "unknown resource",
			params: appwire.NavigationReadParams{Resource: "threads"},
		},
		{
			name:   "missing section",
			params: appwire.NavigationReadParams{Resource: "section"},
		},
		{
			name:   "invalid section",
			params: appwire.NavigationReadParams{Resource: "section", Section: "archived"},
		},
		{
			name:   "section extraneous project",
			params: appwire.NavigationReadParams{Resource: "section", Section: "live", ProjectKey: "p1"},
		},
		{
			name:   "missing pin section id",
			params: appwire.NavigationReadParams{Resource: "pin_section"},
		},
		{
			name:   "invalid catalog",
			params: appwire.NavigationReadParams{Resource: "catalog", Catalog: "all"},
		},
		{
			name:   "missing project key",
			params: appwire.NavigationReadParams{Resource: "project"},
		},
		{
			name:   "unpaged project with tier",
			params: appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1", Tier: "current"},
		},
		{
			name:   "missing project page tier",
			params: appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1"},
		},
		{
			name:   "invalid project page tier",
			params: appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "all"},
		},
		{
			name:   "explicit zero limit",
			params: appwire.NavigationReadParams{Resource: "section", Section: "live", Limit: &zero},
		},
		{
			name: "section limit above cap",
			params: appwire.NavigationReadParams{
				Resource: "section", Section: "live", Limit: uint32Pointer(maxNavigationSectionRows + 1),
			},
		},
		{
			name:   "unpaged manifest with zero offset",
			params: appwire.NavigationReadParams{Resource: "manifest", Offset: &zero},
		},
		{
			name:   "unpaged location with zero limit",
			params: appwire.NavigationReadParams{Resource: "location", Ref: navigationTestSessionID, Limit: &zero},
		},
		{
			name:   "location with malformed ref",
			params: appwire.NavigationReadParams{Resource: "location", Ref: "not a ref"},
		},
		{
			name:   "section with sort key",
			params: appwire.NavigationReadParams{Resource: "section", Section: "live", SortKey: "lastActivity"},
		},
		{
			name:   "catalog with sort key",
			params: appwire.NavigationReadParams{Resource: "catalog", Catalog: "projects", SortKey: "lastActivity"},
		},
		{
			name:   "manifest with sort key",
			params: appwire.NavigationReadParams{Resource: "manifest", SortKey: "lastActivity"},
		},
		{
			name:   "project with unknown sort key",
			params: appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1", SortKey: "recent"},
		},
		{
			name:   "project page with unknown sort key",
			params: appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "current", SortKey: "recent"},
		},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := dispatchNavigationReadResult(t, server, tt.params)
			assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
		})
	}

	_, err := dispatchNavigationReadRaw(t, server, `{"resource":"section","section":"live","offset":4294967296}`)
	assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
	for _, raw := range []string{
		`{"resource":"section","section":"live","projectKey":""}`,
		`{"resource":"section","section":"live","future":true}`,
		`null`,
	} {
		t.Run("reject malformed field set "+raw, func(t *testing.T) {
			_, err := dispatchNavigationReadRaw(t, server, raw)
			assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
		})
	}
}

// Project and project-page reads accept an optional sortKey. "createdAt" is the
// unchanged default and canonicalizes to the empty key, so the default request
// and an explicit "createdAt" share one cache key, view scope, and ETag;
// "lastActivity" is its own representation, scoped with /sort/lastActivity.
func TestHubNavigationReadProjectSortKeyCanonicalizes(t *testing.T) {
	tests := []struct {
		name   string
		params appwire.NavigationReadParams
		want   navigationResourceKey
	}{
		{
			name:   "project default",
			params: appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1"},
			want:   navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p1"},
		},
		{
			name:   "project explicit created",
			params: appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1", SortKey: "createdAt"},
			want:   navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p1"},
		},
		{
			name:   "project recent activity",
			params: appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1", SortKey: "lastActivity"},
			want:   navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p1", SortKey: "lastActivity"},
		},
		{
			name:   "project page default",
			params: appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "current"},
			want:   navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "p1", Tier: "current", Limit: maxNavigationSectionRows},
		},
		{
			name:   "project page explicit created",
			params: appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "current", SortKey: "createdAt"},
			want:   navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "p1", Tier: "current", Limit: maxNavigationSectionRows},
		},
		{
			name:   "project page recent activity",
			params: appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "current", SortKey: "lastActivity"},
			want:   navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "p1", Tier: "current", Limit: maxNavigationSectionRows, SortKey: "lastActivity"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := navigationReadKey(tt.params)
			if err != nil {
				t.Fatalf("navigationReadKey: %v", err)
			}
			if got != tt.want {
				t.Fatalf("key = %+v, want %+v", got, tt.want)
			}
		})
	}

	for _, resource := range []appwire.NavigationReadParams{
		{Resource: "project", ProjectKey: "p1"},
		{Resource: "project_page", ProjectKey: "p1", Tier: "current"},
	} {
		created := resource
		created.SortKey = "createdAt"
		def, err := navigationReadKey(resource)
		if err != nil {
			t.Fatal(err)
		}
		explicit, err := navigationReadKey(created)
		if err != nil {
			t.Fatal(err)
		}
		if explicit.String() != def.String() {
			t.Errorf("%s createdAt key = %s, want default key %s", resource.Resource, explicit.String(), def.String())
		}
		if navigationViewScope(explicit) != navigationViewScope(def) {
			t.Errorf("%s createdAt scope = %q, want default scope %q", resource.Resource, navigationViewScope(explicit), navigationViewScope(def))
		}

		recent := resource
		recent.SortKey = "lastActivity"
		lastActivity, err := navigationReadKey(recent)
		if err != nil {
			t.Fatal(err)
		}
		if lastActivity.String() == def.String() {
			t.Errorf("%s lastActivity key shares the default key %s", resource.Resource, def.String())
		}
		if !strings.HasSuffix(navigationViewScope(lastActivity), "/sort/lastActivity") {
			t.Errorf("%s lastActivity scope = %q, want a /sort/lastActivity suffix", resource.Resource, navigationViewScope(lastActivity))
		}
		if !strings.Contains(lastActivity.String(), "sort_key") {
			t.Errorf("%s lastActivity key = %s, want a sort_key field", resource.Resource, lastActivity.String())
		}
	}
}

func TestHubNavigationReadRejectsIncompleteBaseBeforeService(t *testing.T) {
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, nil)

	for name, raw := range map[string]string{
		"revision omitted": `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","etag":"e"}}`,
		"revision null":    `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":null,"etag":"e"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := dispatchNavigationReadRaw(t, server, raw)
			assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
		})
	}
}

func TestHubNavigationInvalidParamsDoNotExposeRequestContent(t *testing.T) {
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, nil)

	for _, test := range []struct {
		name     string
		sentinel string
		raw      string
	}{
		{
			name:     "decode failure",
			sentinel: "decode-private-sentinel",
			raw:      `{"resource":"manifest","decode-private-sentinel":true}`,
		},
		{
			name:     "semantic validation failure",
			sentinel: "validation-private-sentinel",
			raw:      `{"resource":"validation-private-sentinel"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := dispatchNavigationReadRaw(t, server, test.raw)
			if err == nil {
				t.Fatal("error = nil, want invalid params")
			}
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("error = %T %v, want appwire.WireError", err, err)
			}
			if wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("wire error = %+v, want invalid params", wire)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok || data.EvenerErrorInfo != appwire.ErrorInvalidParams {
				t.Fatalf("wire data = %#v, want invalid params error info", wire.Data)
			}
			encoded, marshalErr := json.Marshal(wire)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			if bytes.Contains(encoded, []byte(test.sentinel)) || strings.Contains(wire.Message, test.sentinel) {
				t.Fatalf("serialized wire error exposed sentinel %q: %s", test.sentinel, encoded)
			}
		})
	}
}

func TestHubNavigationInternalErrorsAreLoggedAndRedacted(t *testing.T) {
	const sentinel = "NAV_PRIVATE_SENTINEL::/private/navigation/path::local:secret-ref::secret-key"
	var logs []string
	source := newTestNavigationSource(testNavigationNow())
	source.err = errors.New("capture failed at " + sentinel)
	server := appserver.NewServer(appserver.ServerConfig{
		ServerName: "test",
		Logf: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	})
	registerNavigationReadHandler(server, newTestNavigationService(t, source))

	_, err := dispatchNavigationReadResult(t, server, appwire.NavigationReadParams{Resource: "manifest"})
	assertNavigationWireError(t, err, appwire.CodeInternalError, appwire.ErrorInternal)
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T %v, want appwire.WireError", err, err)
	}
	encoded, marshalErr := json.Marshal(wire)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if bytes.Contains(encoded, []byte(sentinel)) {
		t.Errorf("serialized wire error exposed sentinel %q: %s", sentinel, encoded)
	}
	data, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	const wantData = `{"evenerErrorInfo":"internal"}`
	if string(data) != wantData {
		t.Errorf("serialized wire error data = %s, want %s", data, wantData)
	}
	if bytes.Contains(data, []byte(sentinel)) {
		t.Errorf("serialized wire error data exposed sentinel %q: %s", sentinel, data)
	}
	joinedLogs := strings.Join(logs, "\n")
	if !strings.Contains(joinedLogs, sentinel) {
		t.Errorf("server diagnostics did not retain internal error details: %q", logs)
	}
}

func TestHubNavigationReadConditionalResponseAndErrorMapping(t *testing.T) {
	source := newNavigationReadTestSource()
	service := newTestNavigationService(t, source)
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, service)

	first := dispatchNavigationRead(t, server, appwire.NavigationReadParams{Resource: "manifest", RepresentationVersion: 3})
	if first.Status != "ok" || first.Representation != appwire.NavigationRepresentationSnapshot {
		t.Fatalf("initial response = %+v, want ok snapshot", first)
	}
	conditional := appwire.NavigationReadParams{
		Resource:              "manifest",
		RepresentationVersion: 3,
		Base:                  &appwire.NavigationReadBase{GenerationID: first.GenerationID, Revision: first.Revision, ETag: first.ETag},
	}
	notModified := dispatchNavigationRead(t, server, conditional)
	if notModified.Status != "not_modified" || len(notModified.Data) != 0 {
		t.Fatalf("conditional response = %+v, want not_modified without data", notModified)
	}
	if notModified.GenerationID != first.GenerationID || notModified.Revision != first.Revision || notModified.ETag != first.ETag {
		t.Fatalf("conditional envelope = %+v, want %+v", notModified, first)
	}

	v3 := func(params appwire.NavigationReadParams) appwire.NavigationReadParams {
		params.RepresentationVersion = 3
		return params
	}
	var err error
	for _, params := range []appwire.NavigationReadParams{
		{Resource: "project", ProjectKey: "missing"},
		{Resource: "pin_section", SectionID: "missing"},
	} {
		_, err = dispatchNavigationReadResult(t, server, v3(params))
		assertNavigationWireError(t, err, appwire.CodeUnavailable, appwire.ErrorActionUnavailable)
	}
	// A location that resolves nowhere is gone, a real answer, not a retryable
	// unavailable error.
	if gone := dispatchNavigationRead(t, server, v3(appwire.NavigationReadParams{Resource: "location", Ref: "missing"})); gone.Status != "gone" || gone.GenerationID == "" {
		t.Fatalf("unknown location = %+v, want gone", gone)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = dispatchNavigationReadResultWithContext(canceled, t, server, v3(appwire.NavigationReadParams{Resource: "manifest"}))
	assertNavigationWireError(t, err, appwire.CodeUnavailable, appwire.ErrorActionUnavailable)

	failingSource := newTestNavigationSource(testNavigationNow())
	failingSource.err = errors.New("capture failed")
	failingService := newTestNavigationService(t, failingSource)
	failingServer := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(failingServer, failingService)
	_, err = dispatchNavigationReadResult(t, failingServer, v3(appwire.NavigationReadParams{Resource: "manifest"}))
	assertNavigationWireError(t, err, appwire.CodeInternalError, appwire.ErrorInternal)

	source.mu.Lock()
	source.inputs.Tree.Live = nil
	source.revision++
	source.mu.Unlock()
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
	changed := dispatchNavigationRead(t, server, conditional)
	if changed.Status != "ok" || changed.Representation != appwire.NavigationRepresentationDelta || changed.Base == nil || *changed.Base != *conditional.Base || changed.Revision == first.Revision {
		t.Fatalf("changed conditional response = %+v, want delta against base %+v at a new revision", changed, *conditional.Base)
	}
	var delta hubapi.NavigationDelta
	if err := json.Unmarshal(changed.Data, &delta); err != nil {
		t.Fatalf("decode v3 delta: %v", err)
	}
	if delta.Metadata == nil {
		t.Fatalf("delta = %+v, want changed manifest metadata", delta)
	}
}

func TestHubNavigationReadIsUnavailableWithoutService(t *testing.T) {
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, nil)

	_, err := dispatchNavigationReadResult(t, server, appwire.NavigationReadParams{Resource: "manifest"})
	assertNavigationWireError(t, err, appwire.CodeUnavailable, appwire.ErrorActionUnavailable)
}

func TestHubNavigationReadIsRegisteredOnTestHubWithoutService(t *testing.T) {
	server := newHubAppServer(hubcore.WebConfig{}, nil)
	if !strings.Contains(strings.Join(server.Router().Methods(), "\n"), appwire.MethodEvenerNavigationRead) {
		t.Fatalf("hub router methods do not include %q", appwire.MethodEvenerNavigationRead)
	}
	_, err := dispatchNavigationReadResult(t, server, appwire.NavigationReadParams{Resource: "manifest"})
	assertNavigationWireError(t, err, appwire.CodeUnavailable, appwire.ErrorActionUnavailable)
}

func TestHubNavigationReadOverAppWireWebSocket(t *testing.T) {
	service := newNavigationReadTestService(t)
	server := newHubAppServerWithNavigation(hubcore.WebConfig{}, nil, service, nil)
	paths := make(chan string, 1)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		server.ServeWebSocket(w, r)
	}))
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	transport, err := appwire.DialWebSocket(ctx, "ws"+httpServer.URL[len("http"):]+"/rpc", httpServer.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close() //nolint:errcheck // test cleanup
	client := appwire.NewClient(transport)
	client.Start(ctx)
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	response, err := appwiretest.NavigationRead(ctx, client, appwire.NavigationReadParams{Resource: "project", ProjectKey: "p1", RepresentationVersion: 3})
	if err != nil {
		t.Fatalf("navigation read: %v", err)
	}
	if response.Status != "ok" || response.Representation != appwire.NavigationRepresentationSnapshot || response.GenerationID == "" || response.Revision == 0 || response.ETag == "" {
		t.Fatalf("response envelope = %+v", response)
	}
	var snapshot hubapi.NavigationSnapshot
	if err := json.Unmarshal(response.Data, &snapshot); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if len(snapshot.Entities) != 2 || len(snapshot.Containers) == 0 {
		t.Fatalf("snapshot = %+v, want 2 entities with containers", snapshot)
	}
	select {
	case path := <-paths:
		if path != "/rpc" {
			t.Fatalf("websocket path = %q, want /rpc", path)
		}
	case <-ctx.Done():
		t.Fatalf("websocket request was not observed: %v", ctx.Err())
	}
}

func newNavigationReadTestSource() *testNavigationSource {
	source := newTestNavigationSource(testNavigationNow())
	source.inputs.Tree.Live = append([]hubcore.TreeNode(nil), source.inputs.Tree.Projects[0].Current...)
	source.inputs.PinSections = []hubcore.PinSection{{ID: "pin-a", Name: "Pinned"}}
	source.inputs.PinAssignments = map[hubcore.ArchiveKey]hubcore.SessionPin{
		hubcore.SessionPinKey("", navigationTestSessionID): {SessionID: navigationTestSessionID, SectionID: "pin-a"},
	}
	return source
}

func newNavigationReadTestService(t *testing.T) *NavigationService {
	t.Helper()
	return newTestNavigationService(t, newNavigationReadTestSource())
}

func testNavigationNow() time.Time {
	return time.Unix(1_700_000_000, 0).UTC()
}

func dispatchNavigationRead(t *testing.T, server *appserver.Server, params appwire.NavigationReadParams) appwire.NavigationReadResponse {
	t.Helper()
	response, err := dispatchNavigationReadResult(t, server, params)
	if err != nil {
		t.Fatalf("navigation read: %v", err)
	}
	return response
}

func dispatchNavigationReadResult(t *testing.T, server *appserver.Server, params appwire.NavigationReadParams) (appwire.NavigationReadResponse, error) {
	t.Helper()
	return dispatchNavigationReadResultWithContext(context.Background(), t, server, params)
}

func dispatchNavigationReadResultWithContext(ctx context.Context, t *testing.T, server *appserver.Server, params appwire.NavigationReadParams) (appwire.NavigationReadResponse, error) {
	t.Helper()
	params.RepresentationVersion = 3
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return dispatchNavigationReadRawContext(ctx, t, server, string(raw))
}

func dispatchNavigationReadRaw(t *testing.T, server *appserver.Server, raw string) (appwire.NavigationReadResponse, error) {
	t.Helper()
	return dispatchNavigationReadRawContext(context.Background(), t, server, raw)
}

func dispatchNavigationReadRawContext(ctx context.Context, t *testing.T, server *appserver.Server, raw string) (appwire.NavigationReadResponse, error) {
	t.Helper()
	result, err := server.Router().Dispatch(ctx, appwire.Request{
		ID:     appwire.NewIntID(1),
		Method: appwire.MethodEvenerNavigationRead,
		Params: json.RawMessage(raw),
	})
	if err != nil {
		return appwire.NavigationReadResponse{}, err
	}
	response, ok := result.(appwire.NavigationReadResponse)
	if !ok {
		t.Fatalf("response type = %T, want appwire.NavigationReadResponse", result)
	}
	return response, nil
}

func assertNavigationWireError(t *testing.T, err error, wantCode int, wantInfo appwire.ErrorInfo) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want code %d", wantCode)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T %v, want appwire.WireError", err, err)
	}
	if wire.Code != wantCode {
		t.Fatalf("wire code = %d, want %d (%v)", wire.Code, wantCode, err)
	}
	data, ok := wire.Data.(appwire.ErrorData)
	if !ok {
		t.Fatalf("wire data = %T, want appwire.ErrorData", wire.Data)
	}
	if data.EvenerErrorInfo != wantInfo {
		t.Fatalf("wire error info = %q, want %q", data.EvenerErrorInfo, wantInfo)
	}
}

func uint32Pointer(value uint32) *uint32 {
	return new(value)
}

func TestHubNavigationFailedDeltaServesSnapshotAndLogs(t *testing.T) {
	var logs []string
	source := newTestNavigationSource(testNavigationNow())
	service := newTestNavigationService(t, source)
	server := appserver.NewServer(appserver.ServerConfig{
		ServerName: "test",
		Logf: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	})
	registerNavigationReadHandler(server, service)

	limit := uint32(1)
	params := appwire.NavigationReadParams{Resource: "project_page", ProjectKey: "p1", Tier: "current", Limit: &limit, RepresentationVersion: 3}
	first := dispatchNavigationRead(t, server, params)
	if first.Status != "ok" || first.Representation != appwire.NavigationRepresentationSnapshot {
		t.Fatalf("initial response = %+v, want ok snapshot", first)
	}
	base := appwire.NavigationReadBase{GenerationID: first.GenerationID, Revision: first.Revision, ETag: first.ETag}
	key := navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "p1", Tier: "current", Limit: limit}
	corruptRetainedNavigationBase(t, service.history, key, base)
	source.changeTitle("handler delta fallback")
	if _, err := service.Refresh(t.Context(), navigationChangeHint{Projects: []string{"p1"}}); err != nil {
		t.Fatal(err)
	}

	params.Base = &base
	changed, err := dispatchNavigationReadResult(t, server, params)
	if err != nil {
		t.Fatalf("read with unreconstructable base: %v", err)
	}
	if changed.Status != "ok" || changed.Representation != appwire.NavigationRepresentationSnapshot || changed.Base != nil {
		t.Fatalf("response = %+v, want ok snapshot without Base", changed)
	}
	if len(logs) == 0 {
		t.Error("server diagnostics did not record the abandoned delta")
	}
}

// A key held by two catalogs reads the first by key alone (#3597). A session
// only the other catalog's project holds is located with that catalog, and a
// project or project page read naming it returns the project that holds the
// session, so a reveal pages the list the session is in (#3799).
func TestHubNavigationLocatesAShadowedSessionInItsOwnCatalog(t *testing.T) {
	now := testNavigationNow()
	node := func(id string) hubcore.TreeNode {
		return hubcore.TreeNode{ID: id, Title: id, Kind: "session", State: "idle", UpdatedAt: now.Add(-time.Hour)}
	}
	const activeID, runID = "01ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	source := newTestNavigationSource(now)
	source.inputs.Tree = hubcore.Tree{Projects: []hubcore.TreeProject{
		{Key: "no-project", Name: "no-project", Current: []hubcore.TreeNode{node(activeID)}},
		{Key: "no-project", Name: "no-project", IsTestRun: true, Current: []hubcore.TreeNode{node(runID)}},
	}}
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, newTestNavigationService(t, source))

	locate := func(id string) map[string]any {
		t.Helper()
		var snapshot struct {
			Metadata map[string]any `json:"metadata"`
		}
		response := dispatchNavigationRead(t, server, appwire.NavigationReadParams{Resource: "location", Ref: "local:" + id})
		if err := json.Unmarshal(response.Data, &snapshot); err != nil {
			t.Fatalf("decode location: %v", err)
		}
		return snapshot.Metadata
	}
	for _, tc := range []struct{ id, other, catalog string }{{activeID, runID, "projects"}, {runID, activeID, "test_runs"}} {
		location := locate(tc.id)
		if location["catalog"] != tc.catalog || location["project_key"] != "no-project" {
			t.Fatalf("location of %s = %v, want project no-project in catalog %s", tc.id, location, tc.catalog)
		}
		for _, params := range []appwire.NavigationReadParams{
			{Resource: "project", ProjectKey: "no-project", Catalog: tc.catalog},
			{Resource: "project_page", ProjectKey: "no-project", Catalog: tc.catalog, Tier: "current"},
		} {
			response := dispatchNavigationRead(t, server, params)
			if !bytes.Contains(response.Data, []byte(tc.id)) || bytes.Contains(response.Data, []byte(tc.other)) {
				t.Fatalf("%s read in catalog %s does not hold just %s: %s", params.Resource, tc.catalog, tc.id, response.Data)
			}
		}
	}
	if _, err := dispatchNavigationReadResult(t, server, appwire.NavigationReadParams{Resource: "project", ProjectKey: "no-project", Catalog: "bogus"}); err == nil {
		t.Fatal("a project read naming an unknown catalog was accepted")
	}
	// By key alone the first catalog's project answers, as before.
	if response := dispatchNavigationRead(t, server, appwire.NavigationReadParams{Resource: "project", ProjectKey: "no-project"}); !bytes.Contains(response.Data, []byte(activeID)) {
		t.Fatalf("project read by key alone does not hold the first catalog's session: %s", response.Data)
	}
}
