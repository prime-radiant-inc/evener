package schema

import (
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

// TestLoadSessionMetaFS_MemMapWrappersRoundTrip asserts readMetaFile reads
// from the in-memory filesystem when the afero.Fs is a ReadOnlyFs or
// BasePathFs wrapping a MemMapFs, not a wrapper over OsFs. The doc comment
// claims in-memory filesystems fall back to afero.ReadFile; the code pre-fix
// contradicted it for wrapper shapes: readMetaFile unwrapped ReadOnlyFs and
// BasePathFs unconditionally and called readFileNoFollowOS (the real
// filesystem), so the read silently hit the OS filesystem instead of the
// in-memory FS, returning a spurious ENOENT. Post-fix the unwrap is
// conditional on the wrapped source being OS-backed; wrappers over MemMapFs
// fall back to afero.ReadFile and the in-memory content comes back.
//
// ReadOnlyFs passes paths through unchanged, so the fixture is written at
// /state/sessions/<id>.meta.json for dir=/state. BasePathFs remaps paths via
// RealPath, so with dir=/ that same path maps to
// /state/sessions/<id>.meta.json in the MemMapFs backing.
func TestLoadSessionMetaFS_MemMapWrappersRoundTrip(t *testing.T) {
	t.Parallel()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	tests := []struct {
		name string
		dir  string
		wrap func(afero.Fs) afero.Fs
	}{
		{
			name: "read_only_fs",
			dir:  "/state",
			wrap: afero.NewReadOnlyFs,
		},
		{
			name: "base_path_fs",
			dir:  "/",
			wrap: func(fs afero.Fs) afero.Fs { return afero.NewBasePathFs(fs, "/state") },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mem := afero.NewMemMapFs()
			if err := afero.WriteFile(mem, filepath.Join("/state", SessionsSubdir, id+".meta.json"),
				[]byte(`{"id":"`+id+`","name":"from-mem"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := loadSessionMetaFS(tc.wrap(mem), tc.dir, id)
			if err != nil {
				t.Fatalf("loadSessionMetaFS through %s(MemMapFs): %v", tc.name, err)
			}
			if got.ID != id {
				t.Fatalf("meta ID = %q, want %q", got.ID, id)
			}
			if got.Name != "from-mem" {
				t.Fatalf("meta Name = %q, want %q (in-memory content did not round-trip)", got.Name, "from-mem")
			}
		})
	}
}
