package hub

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestNavigationRemoteThreadGroupsByProjectDirNotWorkingDir(t *testing.T) {
	want := wantProject(t, t.TempDir())
	const (
		home    = "/remote/host/project-a"
		runtime = "/remote/host/project-b"
	)
	thread := appwire.Thread{
		ID:          "remote-resumed",
		SessionID:   "remote-resumed",
		Source:      "host-a",
		ProjectID:   want.ID,
		ProjectPath: home,
		ProjectDir:  home,
		CWD:         runtime,
		Path:        "project-a",
		Status:      appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		Evener:      appwire.EvenerThread{Ref: "host-a:remote-resumed"},
	}
	projection := remoteNavigationProjection(t, []appwire.Thread{thread})
	if _, ok := projection.projects[want.ID]; !ok {
		t.Fatalf("remote thread missing from project %q; projected projects=%d", want.ID, len(projection.projects))
	}
	if _, ok := projection.projects["no-project"]; ok {
		t.Fatalf("remote thread grouped as no-project instead of project home %q", want.ID)
	}
}
