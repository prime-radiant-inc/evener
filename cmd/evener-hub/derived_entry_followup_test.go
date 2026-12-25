package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

const (
	followUpProject = "delegates-0000000000"
	followUpHTML    = "<button>+</button>"
)

var followUpLongText = strings.Repeat("long-answer-", 1024)

// followUpFixture is a delegate without metadata whose history names a long
// item, an image and an HTML display, with the item already read truncated.
type followUpFixture struct {
	savedDelegates
	id         string
	cfg        hubcore.WebConfig
	web        http.Handler
	operations *sessionOperations
	item       appwire.ThreadItem
	displayID  string
}

func newFollowUpFixture(t *testing.T, kind string) followUpFixture {
	t.Helper()
	f := followUpFixture{savedDelegates: seedSavedDelegates(t), id: identifier.MustNewSessionID()}
	page := filepath.Join(t.TempDir(), "page.html")
	if err := os.WriteFile(page, []byte(followUpHTML), 0o600); err != nil {
		t.Fatal(err)
	}
	display, err := htmlapps.Publish(t.Context(), f.stateDir, f.id, "call_display", "page.html", func(string) (*os.File, error) { return os.Open(page) })
	if err != nil {
		t.Fatal(err)
	}
	f.displayID = display.DisplayID
	state, err := json.Marshal(display)
	if err != nil {
		t.Fatal(err)
	}
	results := schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_shot", Name: "screenshot", Content: "captured", ImageData: sessionImageTestPNG, ImageMediaType: "image/png"}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_display", Name: "display_html", Content: string(state), ToolState: state}},
	}}}
	f.writeDelegate(
		t, f.stateDir, f.id, f.rootID,
		execution("turn_big", results),
		execution("turn_big", schema.NewTurn(schema.TurnAssistant, llm.Assistant(followUpLongText))),
		completedExecution("turn_big"),
	)
	f.writeJournal(t, f.id)
	f.damage(t, kind, f.id)
	f.cfg = f.config(t)
	if f.cfg.DeletionStore, err = hubcore.NewDeletionStore(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// A hub finishes the deletions it finds at startup, so it starts first.
	f.web = NewWebServer(f.cfg).Handler()
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	f.operations = &sessionOperations{cfg: f.cfg, sources: sources}
	read, err := f.operations.read(t.Context(), appwire.ThreadReadParams{
		Ref: localAppRef(f.id), IncludeTurns: true, ItemLimit: 1,
		TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn_big"}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	f.item = truncatedItemWithCursor(t, read)
	return f
}

func (f followUpFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "127.0.0.1:9180"
	rec := httptest.NewRecorder()
	f.web.ServeHTTP(rec, req)
	return rec
}

// followUps are the requests a client makes for what a history read names.
// serve requires the content; refused reports whether the hub withholds it.
var followUps = map[string]struct {
	serve   func(*testing.T, followUpFixture)
	refused func(*testing.T, followUpFixture) bool
}{
	"rest of a truncated item": {
		serve: func(t *testing.T, f followUpFixture) {
			restored := fetchedThreadItem(t, f.operations, localAppRef(f.id), f.item.FetchCursor)
			if restored.Text != followUpLongText {
				t.Errorf("fetched item holds %d bytes, want %d", len(restored.Text), len(followUpLongText))
			}
		},
		refused: func(t *testing.T, f followUpFixture) bool {
			_, err := f.operations.fetch(t.Context(), appwire.SessionFetchRequest{Ref: localAppRef(f.id), FetchCursor: f.item.FetchCursor})
			return isStaleItemCursor(err)
		},
	},
	"image over HTTP": {
		serve: func(t *testing.T, f followUpFixture) {
			got := f.get(t, sessionImageURL(f.id, imageSha(sessionImageTestPNG)))
			if got.Code != http.StatusOK || got.Body.String() != string(sessionImageTestPNG) {
				t.Errorf("image = %d, %d bytes", got.Code, got.Body.Len())
			}
		},
		refused: func(t *testing.T, f followUpFixture) bool {
			return f.get(t, sessionImageURL(f.id, imageSha(sessionImageTestPNG))).Code == http.StatusNotFound
		},
	},
	"image over AppWire": {
		serve: func(t *testing.T, f followUpFixture) {
			got, err := sessionImageFromHub(t.Context(), f.cfg, nil, appwire.SessionImageParams{SessionID: f.id, SHA: imageSha(sessionImageTestPNG)})
			if err != nil || !bytes.Equal(got.Data, sessionImageTestPNG) {
				t.Errorf("image = %d bytes, %v", len(got.Data), err)
			}
		},
		refused: func(t *testing.T, f followUpFixture) bool {
			_, err := sessionImageFromHub(t.Context(), f.cfg, nil, appwire.SessionImageParams{SessionID: f.id, SHA: imageSha(sessionImageTestPNG)})
			return err != nil && sessionImageErrorInfo(t, err) == string(appwire.ErrorResourceNotFound)
		},
	},
	"HTML display": {
		serve: func(t *testing.T, f followUpFixture) {
			got, err := localHTMLDisplay(t.Context(), f.cfg, appwire.HTMLDisplayReadParams{SessionID: f.id, DisplayID: f.displayID})
			if err != nil || string(got.Data) != followUpHTML {
				t.Errorf("display = %d bytes, %v", len(got.Data), err)
			}
		},
		refused: func(t *testing.T, f followUpFixture) bool {
			_, err := localHTMLDisplay(t.Context(), f.cfg, appwire.HTMLDisplayReadParams{SessionID: f.id, DisplayID: f.displayID})
			return err != nil && sessionImageErrorInfo(t, err) == string(appwire.ErrorResourceNotFound)
		},
	},
}

func isStaleItemCursor(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return false
	}
	data, ok := wire.Data.(appwire.ErrorData)
	return ok && data.EvenerErrorInfo == appwire.ErrorTranscriptItemCursorStale
}

func TestDelegateWithoutMetadataServesWhatItsHistoryNames(t *testing.T) {
	for kind := range metaDamage {
		t.Run(kind, func(t *testing.T) {
			f := newFollowUpFixture(t, kind)
			indexed := f.cfg.Past.Len()
			before := snapshotTree(t, f.root)
			for name, followUp := range followUps {
				t.Run(name, func(t *testing.T) { followUp.serve(t, f) })
			}
			requireSameTree(t, before, snapshotTree(t, f.root))
			if _, ok := pastEntryForRead(f.cfg, appwire.ThreadReadParams{Ref: localAppRef(f.id)}); ok || f.cfg.Past.Len() != indexed {
				t.Errorf("a follow-up made the delegate known to acting callers")
			}
		})
	}
}

func TestDelegateWithoutMetadataFollowUpsAreRefused(t *testing.T) {
	for reason, prepare := range map[string]func(*testing.T, followUpFixture){
		"no journal names it": func(t *testing.T, f followUpFixture) { f.writeJournal(t, identifier.MustNewSessionID()) },
		"its deletion has begun": func(t *testing.T, f followUpFixture) {
			if _, err := f.cfg.DeletionStore.BeginSession(followUpProject, hubcore.DeletionTarget{Ref: localAppRef(f.id), ThreadID: f.id}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(reason, func(t *testing.T) {
			f := newFollowUpFixture(t, "missing")
			prepare(t, f)
			for name, followUp := range followUps {
				t.Run(name, func(t *testing.T) {
					if !followUp.refused(t, f) {
						t.Error("the follow-up was not refused as for an unknown session")
					}
				})
			}
		})
	}
}

// A cursor names one history, and another delegate's is a different one.
func TestDelegateWithoutMetadataFetchKeepsItsIncarnation(t *testing.T) {
	f := newFollowUpFixture(t, "missing")
	f.writeJournal(t, f.id, f.childID)
	f.damage(t, "missing", f.childID)
	f.cfg.Past = newRebuiltPastIndex(t, filepath.Join(f.root, "projects", "*"))
	ref := localAppRef(f.id)
	cursor, identity, err := appitempaging.DecodeFetchCursorForRef(f.item.FetchCursor, ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetchSavedTranscriptItem(t.Context(), f.cfg, ref, f.id, identity, cursor); err != nil {
		t.Errorf("fetch from the cursor's own history: %v", err)
	}
	if _, ok := derivedEntryForRead(t.Context(), f.cfg, appwire.ThreadReadParams{ThreadID: f.childID}); !ok {
		t.Fatal("the other delegate is not readable")
	}
	if _, err := fetchSavedTranscriptItem(t.Context(), f.cfg, ref, f.childID, identity, cursor); !isStaleItemCursor(err) {
		t.Errorf("fetch from another history: %v", err)
	}
}
