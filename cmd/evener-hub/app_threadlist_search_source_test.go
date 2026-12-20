package hub

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// A row from a source that applies the search text itself must survive the
// controller's filter even when its bounded title does not carry the term; a
// source without that contract keeps the literal title filter. The remote
// source is the real RemoteHubSource over a scripted AppWire peer, so the test
// also pins that it advertises the contract and forwards SearchTerm.
func TestThreadListTrustsASourceThatSearchesText(t *testing.T) {
	const term = "щёлк"
	thread := appwire.Thread{
		ID:        "th_remote",
		SessionID: "th_remote",
		Source:    "local",
		Name:      "bounded title",
		Evener:    appwire.EvenerThread{Ref: "local:th_remote"},
	}
	remoteClient, calls := newScriptedRemoteHub(t, func(method string, _ json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{thread}}
		default:
			return appwire.EmptyResponse{}
		}
	})
	remote := appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	for name, tc := range map[string]struct {
		source   appsource.Source
		included bool
	}{
		"source searches text":      {source: remote, included: true},
		"source does not search it": {source: &listThreadSource{id: "remote", thread: thread}, included: false},
	} {
		t.Run(name, func(t *testing.T) {
			sources := appsource.NewRegistry()
			sources.Add(tc.source)
			resp, err := hubThreadList(context.Background(), hubcore.WebConfig{}, sources, appwire.ThreadListParams{
				SearchTerm: term,
			})
			if err != nil {
				t.Fatalf("hubThreadList: %v", err)
			}
			found := len(resp.Data) == 1 && resp.Data[0].ID == thread.ID
			if found != tc.included {
				t.Fatalf("thread list data = %+v, want included=%v", resp.Data, tc.included)
			}
			if !tc.included {
				return
			}
			forwarded := scriptedRemoteHubParams[appwire.ThreadListParams](t, calls(), appwire.MethodThreadList)
			if len(forwarded) != 1 || forwarded[0].SearchTerm != term {
				t.Fatalf("forwarded thread/list params = %+v, want SearchTerm %q", forwarded, term)
			}
		})
	}
}

// A live local row carries only its bounded title, so the controller cannot
// re-run the text filter over it. The index still answers the query against
// the full prompt, and the row must be admitted through that answer.
func TestThreadListFindsALiveLocalPromptMatchBeyondTheTitle(t *testing.T) {
	const term = "щёлк"
	root := t.TempDir()
	project := filepath.Join(root, "projects", "project-live-0000000000")
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID:             mustSessionID(t),
		OriginalPrompt: strings.Repeat("filler words before the interesting part ", 10) + term,
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
	}); err != nil {
		t.Fatalf("save meta: %v", err)
	}
	idx := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "projects", "*"), filepath.Join(t.TempDir(), "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	id := idx.Rows()[0].ID
	live := appwire.Thread{
		ID:        id,
		SessionID: id,
		Source:    appwire.LocalSourceID,
		Name:      "bounded title",
		Evener:    appwire.EvenerThread{Ref: "local:" + id},
	}
	sources := appsource.NewRegistry()
	sources.Add(&listThreadSource{id: appwire.LocalSourceID, thread: live})
	resp, err := hubThreadList(context.Background(), hubcore.WebConfig{Past: idx}, sources, appwire.ThreadListParams{
		SearchTerm: term,
	})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != id {
		t.Fatalf("thread list data = %+v, want the live row %s admitted by its prompt match", resp.Data, id)
	}
}
