package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

// The daemon of a session serves its delegates too. A client that opened one
// of them while no daemon ran holds saved history, so a resumed session tells
// the readers of its whole subtree to read again, and nobody else.
func TestResumedSessionTellsReadersOfItsDelegates(t *testing.T) {
	const (
		session  = "0324xDAOrBlzzevXqwIzP1"
		helper   = "0324xDB9q0bfRL3ndarAo3"
		nested   = "0324xDB5wKYMd0d2CTYrSN"
		stranger = "0324xDeZsy6RQa00lTmWPm"
	)
	project := filepath.Join(t.TempDir(), "work-LDKBH8p5FL")
	for _, id := range []string{session, helper, nested, stranger} {
		if err := schema.SaveSessionMeta(project, schema.SessionMeta{ID: id, CreatedAt: time.Unix(1, 0), UpdatedAt: time.Unix(1, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	created := func(seq int, delegate, parent, child string) map[string]any {
		return map[string]any{"events": []any{map[string]any{
			"kind": "delegate_created", "seq": seq, "delegate_id": delegate, "ts": time.Unix(1, 0),
			"created": map[string]any{"descriptor": map[string]any{
				"child_session_id": child, "transcript_ref": localAppRef(child), "parent_delegate_id": parent,
				"owner_session_id": session, "visible_session_id": session,
				"task": "look", "agent_type": "default", "resolved_profile_id": "p", "resolved_model": "m",
				"frozen_role_prompt": "r", "working_dir": "/", "local_env_policy": "default", "resumable": true,
				"tool_name_ceiling": []string{"communicate"},
			}},
		}}}
	}
	var journal strings.Builder
	lines := json.NewEncoder(&journal)
	for _, line := range []any{
		map[string]any{"version": 1},
		created(1, "dlg_0324xDB9q0aEY9nXeyQ8AW", "", helper),
		created(2, "dlg_0324xDB9q0aEY9nXeyQ8AX", "dlg_0324xDB9q0aEY9nXeyQ8AW", nested),
	} {
		if err := lines.Encode(line); err != nil {
			t.Fatal(err)
		}
	}
	path := schema.SessionDelegateJournalPath(project, session)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(journal.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	server := appserver.NewServer(appserver.ServerConfig{})
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	const open = "test/open"
	appserver.HandleTyped(server.Router(), open, func(ctx context.Context, ref string) (struct{}, error) {
		return struct{}{}, appserver.SubscribeWithAdmission(ctx, ref, false)
	})
	web := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(web.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	transport, err := appwire.DialWebSocket(ctx, "ws"+strings.TrimPrefix(web.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(ctx)
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{helper, nested, stranger} {
		if err := client.Request(ctx, open, localAppRef(id), nil); err != nil {
			t.Fatal(err)
		}
	}

	relay := newHubRelay(server, hubcore.WebConfig{Past: hubcore.NewPastIndex(project)}, nil)
	relay.resyncResumedThread(appwire.Thread{ID: session})
	const last = "test/last"
	server.BroadcastAll(last, struct{}{})

	var told []string
	for {
		select {
		case <-ctx.Done():
			t.Fatal("the connection delivered nothing more")
		case n := <-client.Notifications():
			if n.Method == last {
				slices.Sort(told)
				want := []string{helper, nested}
				slices.Sort(want)
				if !slices.Equal(told, want) {
					t.Fatalf("told to read again: %v, want %v", told, want)
				}
				return
			}
			if n.Method != appwire.NotifyEvenerThreadResync {
				continue
			}
			var params appwire.ThreadResyncParams
			if err := json.Unmarshal(n.Params, &params); err != nil {
				t.Fatal(err)
			}
			told = append(told, params.ThreadID)
		}
	}
}
