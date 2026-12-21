package hub

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestThreadListCarriesStateBucketProjectWhenHomeDeletedAndRuntimeSurvives(t *testing.T) {
	runtimeDir := t.TempDir()
	deletedHome := filepath.Join(t.TempDir(), "deleted-home")
	const stateProjectID = "project-home-0000000000"
	now := time.Unix(1700000000, 0).UTC()
	idx, sessionID, _ := seedPastProjectState(t, "project-home", "", schema.SessionMeta{
		ProfileID:  "openai",
		Model:      "gpt-5",
		ProjectDir: deletedHome,
		EnvInfo:    schema.EnvironmentInfo{WorkingDir: runtimeDir},
		CreatedAt:  now,
		UpdatedAt:  now,
	}, func(string, string) {})
	cfg := hubcore.WebConfig{Past: idx}

	response, err := hubThreadList(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	var listed *appwire.Thread
	for i := range response.Data {
		if response.Data[i].ID == sessionID {
			listed = &response.Data[i]
			break
		}
	}
	if listed == nil {
		t.Fatalf("saved session missing from thread/list: %+v", response.Data)
	}
	if listed.ProjectID != stateProjectID {
		t.Fatalf("thread/list ProjectID = %q, want indexed state bucket project %q", listed.ProjectID, stateProjectID)
	}
	if listed.ProjectPath != "" {
		t.Fatalf("thread/list ProjectPath = %q, want empty without a canonical launch path", listed.ProjectPath)
	}

	remote := *listed
	remote.Source = "host-a"
	remote.Evener.Ref = "host-a:" + sessionID
	projection := remoteNavigationProjection(t, []appwire.Thread{remote})
	location, ok := projection.locations[remote.Evener.Ref]
	if !ok {
		t.Fatalf("remote session missing from navigation projection: %+v", projection.locations)
	}
	if location.ProjectKey != stateProjectID {
		t.Fatalf("remote session grouped under %q, want state bucket project %q", location.ProjectKey, stateProjectID)
	}
	if _, ok := projection.projects[stateProjectID]; !ok {
		t.Fatalf("state bucket project %q missing from projected projects", stateProjectID)
	}
}
