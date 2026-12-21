package hub

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

func TestNavigationRemoteThreadsGroupByProjectDirWithSharedRuntimeCWD(t *testing.T) {
	const (
		homeA         = "/remote/host/project-a"
		homeB         = "/remote/host/project-b"
		sharedRuntime = "/remote/host/runtime"
	)
	wantA := wantProject(t, t.TempDir())
	wantB := wantProject(t, t.TempDir())
	thread := func(id, home string, want identifier.Project) appwire.Thread {
		return appwire.Thread{
			ID:          id,
			SessionID:   id,
			Source:      "host-a",
			ProjectID:   want.ID,
			ProjectPath: home,
			ProjectDir:  home,
			CWD:         sharedRuntime,
			Path:        filepath.Base(home),
			Status:      appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener:      appwire.EvenerThread{Ref: "host-a:" + id},
		}
	}
	projection := remoteNavigationProjection(t, []appwire.Thread{
		thread("remote-a", homeA, wantA),
		thread("remote-b", homeB, wantB),
	})
	for ref, want := range map[string]identifier.Project{
		"host-a:remote-a": wantA,
		"host-a:remote-b": wantB,
	} {
		location, ok := projection.locations[ref]
		if !ok {
			t.Fatalf("remote session %s missing from navigation projection", ref)
		}
		if location.ProjectKey != want.ID {
			t.Fatalf("remote session %s grouped under project %q, want its own project %q", ref, location.ProjectKey, want.ID)
		}
		if _, ok := projection.projects[want.ID]; !ok {
			t.Fatalf("remote session %s's project %q missing from projected projects", ref, want.ID)
		}
	}
	if _, ok := projection.projects["no-project"]; ok {
		t.Fatal("remote sessions grouped as no-project despite recorded project homes")
	}
}
