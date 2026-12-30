package transcriptsearch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/transcript/transcripttest"
)

// --- parentBucketAndID ---

func TestS4covParentBucketAndID(t *testing.T) {
	t.Parallel()

	t.Run("Empty", func(t *testing.T) {
		t.Parallel()
		bucket, id, scope, err := parentBucketAndID("", "/state/dir", "02wMz5TxvEMoJEDTDGOTil")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if bucket != "/state/dir" || id != "02wMz5TxvEMoJEDTDGOTil" || scope != scopeCurrentProject {
			t.Fatalf("got (%q,%q,%q)", bucket, id, scope)
		}
	})

	t.Run("Current", func(t *testing.T) {
		t.Parallel()
		bucket, id, scope, err := parentBucketAndID("current", "/state/dir", "02wMz5TxvEMoJEDTDGOTil")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if bucket != "/state/dir" || id != "02wMz5TxvEMoJEDTDGOTil" || scope != scopeCurrentProject {
			t.Fatalf("got (%q,%q,%q)", bucket, id, scope)
		}
	})

	t.Run("LocalRef", func(t *testing.T) {
		t.Parallel()
		bucket, id, scope, err := parentBucketAndID("local:02wMz5Txv2enqVTitaig6F", "/state/dir", "02wMz5TxvEMoJEDTDGOTil")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if bucket != "/state/dir" || id != "02wMz5Txv2enqVTitaig6F" || scope != scopeCurrentProject {
			t.Fatalf("got (%q,%q,%q)", bucket, id, scope)
		}
	})

	t.Run("ProjRef", func(t *testing.T) {
		t.Parallel()
		sh := transcripttest.NewStateHome(t)
		current := transcripttest.NewBucketUnder(t, sh)
		bucket, id, scope, err := parentBucketAndID("proj:project-a-0123456789:02wMz5Txv47YP64RR3B9YJ", current, "02wMz5TxvEMoJEDTDGOTil")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		want := filepath.Join(sh, "evener", "projects", "project-a-0123456789")
		if bucket != want {
			t.Fatalf("bucket = %q, want %q", bucket, want)
		}
		if id != "02wMz5Txv47YP64RR3B9YJ" || scope != scopeAllProjects {
			t.Fatalf("id=%q scope=%q", id, scope)
		}
	})

	t.Run("ProjRefFlatStateDir", func(t *testing.T) {
		t.Parallel()
		flat := filepath.Join(t.TempDir(), "flat")
		if err := os.MkdirAll(flat, 0o755); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := parentBucketAndID("proj:project-a-0123456789:02wMz5Txv47YP64RR3B9YJ", flat, "02wMz5TxvEMoJEDTDGOTil")
		if err == nil || !strings.Contains(err.Error(), "no project root") {
			t.Fatalf("err = %v, want 'no project root'", err)
		}
	})

	t.Run("BadRef", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := parentBucketAndID("proj:bad", "/state/dir", "01CUR")
		if err == nil {
			t.Fatalf("expected DecodeRef error for malformed proj ref")
		}
	})

	t.Run("BareValidID", func(t *testing.T) {
		t.Parallel()
		bucket, id, scope, err := parentBucketAndID("02wMz5Txv5aIxgf9yVdd0N", "/state/dir", "02wMz5TxvEMoJEDTDGOTil")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if bucket != "/state/dir" || id != "02wMz5Txv5aIxgf9yVdd0N" || scope != scopeCurrentProject {
			t.Fatalf("got (%q,%q,%q)", bucket, id, scope)
		}
	})

	t.Run("BareInvalidID", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := parentBucketAndID("bad/id", "/state/dir", "01CUR")
		if err == nil || !strings.Contains(err.Error(), "invalid session selector") {
			t.Fatalf("err = %v, want 'invalid session selector'", err)
		}
	})
}
