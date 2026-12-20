package hub

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/llm"
)

// The writer creates the mirror directory before opening SQLite. Detect that
// attempt without waiting for the held transaction's busy timeout.
type historySearchFS struct {
	afero.Fs
	beforeWrite func()
}

func (fs historySearchFS) MkdirAll(name string, mode os.FileMode) error {
	fs.beforeWrite()
	return fs.Fs.MkdirAll(name, mode)
}

func TestHistoryReadDoesNotWaitForFTSWriter(t *testing.T) {
	for _, path := range []string{"roster", "saved"} {
		t.Run(path, func(t *testing.T) {
			root := t.TempDir()
			project := hubtest.ProjectDir(t, root, "history")
			dbPath := filepath.Join(t.TempDir(), "search.db")
			past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "*"), dbPath))
			meta := schema.SessionMeta{ID: hubtest.SessionID(t), OriginalPrompt: strings.Repeat("header ", 40)}
			if path == "roster" {
				if err := schema.SaveSessionMeta(project, meta); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := past.RebuildContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			meta.OriginalPrompt += "новый"
			meta.AcceptedInputTurns = 1
			seedPastJournal(t, project, meta.ID, "", meta,
				execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("saved"))),
				completedExecution("turn_m1"))
			holder, err := sql.Open("sqlite", "file:"+dbPath+"?_txlock=immediate")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Close() }()
			tx, err := holder.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			past.SetFs(historySearchFS{afero.NewOsFs(), func() { t.Fatal("history entered the search writer") }})
			changes := 0
			past.SetOnRootChange(func() { changes++ })
			if path == "roster" {
				refreshPastOnStatus(past)(meta.ID)
			} else {
				ops := sessionOperations{cfg: hubcore.WebConfig{Past: past}, sources: appsource.NewRegistry()}
				resp, err := ops.read(t.Context(), appwire.ThreadReadParams{Ref: "local:" + meta.ID, IncludeTurns: true}, false)
				if err != nil || resp.Thread.ID != meta.ID || len(resp.Thread.Turns) != 1 {
					t.Fatalf("saved read id=%q turns=%d err=%v", resp.Thread.ID, len(resp.Thread.Turns), err)
				}
			}
			if e, ok := past.FindIndexed(meta.ID); !ok || e.Row().AcceptedInputTurns != 1 || changes != 1 {
				t.Fatalf("resident row indexed=%v inputs=%d changes=%d", ok, e.Row().AcceptedInputTurns, changes)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			past.SetFs(afero.NewOsFs())
			if hits := past.Search("новый", 1, 0); len(hits) != 1 || hits[0].Row().ID != meta.ID || changes != 1 {
				t.Fatalf("search catch-up hits=%d changes=%d", len(hits), changes)
			}
		})
	}
}
