package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

// mutationStatusStubSource forwards the status query for one registered host
// and records that it was asked; the embedded nil Source makes any other call a
// panic, proving the hub routed through the source interface.
type mutationStatusStubSource struct {
	appsource.Source
	id       string
	receipts []appwire.MutationReceipt
	calls    int
}

func (s *mutationStatusStubSource) ID() string { return s.id }

func (s *mutationStatusStubSource) MutationStatus(context.Context, appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
	s.calls++
	return appwire.MutationStatusResponse{Receipts: s.receipts}, nil
}

func TestMutationStatusForwardsToRemoteSource(t *testing.T) {
	t.Parallel()
	stub := &mutationStatusStubSource{id: "h1", receipts: []appwire.MutationReceipt{{ClientMutationID: "cm_remote"}}}
	registry := appsource.NewRegistry()
	registry.Add(stub)
	resp, err := hubMutationStatus(t.Context(), hubcore.WebConfig{}, registry, appwire.MutationStatusParams{
		Ref:               "h1:th_remote",
		ClientMutationIDs: []string{"cm_remote"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus: %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("source calls = %d, want 1", stub.calls)
	}
	if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_remote" {
		t.Fatalf("receipts = %+v, want cm_remote", resp.Receipts)
	}
}

// TestMutationStatusRemoteEmptyReceiptsSerializesAsArray pins that a live
// source that knows none of the named ids answers with [] rather than null.
func TestMutationStatusRemoteEmptyReceiptsSerializesAsArray(t *testing.T) {
	t.Parallel()
	stub := &mutationStatusStubSource{id: "h1"}
	registry := appsource.NewRegistry()
	registry.Add(stub)
	resp, err := hubMutationStatus(t.Context(), hubcore.WebConfig{}, registry, appwire.MutationStatusParams{
		Ref:               "h1:th_remote",
		ClientMutationIDs: []string{"cm_unknown"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus: %v", err)
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal mutation status: %v", err)
	}
	if got, want := string(encoded), `{"receipts":[]}`; got != want {
		t.Fatalf("mutation status = %s, want %s", got, want)
	}
}

func TestMutationStatusReadsLiveLocalDaemon(t *testing.T) {
	t.Parallel()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodEvenerMutationStatus, func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
		return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{{ClientMutationID: params.ClientMutationIDs[0], ThreadID: sessionID}}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(httpServer.Close)
	entry := withSyntheticIdentity(rendezvous.Entry{
		PID:       os.Getpid(),
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws" + strings.TrimPrefix(httpServer.URL, "http"),
		SourceID:  "local",
		ThreadID:  sessionID,
		SessionID: sessionID,
	})
	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
		return []rendezvous.Entry{entry}
	}, httpServer.Client()))
	resp, err := hubMutationStatus(t.Context(), hubcore.WebConfig{}, registry, appwire.MutationStatusParams{
		Ref:               "local:" + sessionID,
		ClientMutationIDs: []string{"cm_live"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus: %v", err)
	}
	if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_live" {
		t.Fatalf("receipts = %+v, want cm_live", resp.Receipts)
	}
}

func TestMutationStatusLiveIgnoresCorruptLocalNativeJournal(t *testing.T) {
	t.Parallel()
	cfg, sessionID, _ := savedACPThread(t)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatalf("saved ACP thread %s is not in the past index", sessionID)
	}
	mutDir := filepath.Join(entry.StateDir, "mutations")
	if err := os.MkdirAll(mutDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mutDir, sessionID+".json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodEvenerMutationStatus, func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
		return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{{ClientMutationID: params.ClientMutationIDs[0], ThreadID: sessionID}}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(httpServer.Close)
	rvEntry := withSyntheticIdentity(rendezvous.Entry{
		PID:       os.Getpid(),
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws" + strings.TrimPrefix(httpServer.URL, "http"),
		SourceID:  "local",
		ThreadID:  sessionID,
		SessionID: sessionID,
	})
	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry {
		return []rendezvous.Entry{rvEntry}
	}, httpServer.Client()))

	resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
		Ref:               "local:" + sessionID,
		ClientMutationIDs: []string{"cm_live"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus with corrupt local native journal failed: %v", err)
	}
	if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "cm_live" {
		t.Fatalf("receipts = %+v, want cm_live", resp.Receipts)
	}
}
