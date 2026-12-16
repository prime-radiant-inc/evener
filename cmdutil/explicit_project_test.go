package cmdutil

import "testing"

func TestExplicitProjectBucket(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	wd := t.TempDir()
	want, bucket, err := DefaultProjectStateDir(wd)
	if err != nil {
		t.Fatal(err)
	}
	if got := ProjectForExplicitStateDir(wd, bucket); got != want || got.ID == "" {
		t.Fatalf("project: %+v", got)
	}
	if got := ProjectForExplicitStateDir(wd, t.TempDir()); got.ID != "" {
		t.Fatalf("custom bucket acquired project: %+v", got)
	}
}
