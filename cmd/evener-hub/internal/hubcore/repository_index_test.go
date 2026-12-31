package hubcore

import (
	"slices"
	"testing"
)

// The index lists a repository's members local first, then by source, key and
// directory. A row that recorded no repository, and the "no-project" catch-all
// whatever it recorded, is a member of no repository.
func TestBuildRepositoryIndexOrdersLocalFirst(t *testing.T) {
	t.Parallel()
	const repository = "github.com/owner/repo"
	local := func(key, dir string, sources []string) TreeProject {
		return TreeProject{Key: key, Name: key, Repository: repository, WorkingDir: dir, Sources: sources}
	}
	projects := []TreeProject{
		{Key: "c", Name: "c", Repository: repository, WorkingDir: "/c", Sources: []string{"sfo"}},
		// The tree spells a controller-owned row's sources as [""], while a
		// row built without sources is the controller's own as well.
		local("a", "/a", []string{""}),
		local("b", "/b", nil),
		{Key: "plain", Name: "plain", Sources: []string{""}},
		{Key: "no-project", Name: "(no project)", Repository: repository, Sources: []string{"host-a"}},
	}

	index := BuildRepositoryIndex(projects)

	want := []TreeProjectMember{
		{Key: "a", Source: "", WorkingDir: "/a"},
		{Key: "b", Source: "", WorkingDir: "/b"},
		{Key: "c", Source: "sfo", WorkingDir: "/c"},
	}
	if got, ok := index[repository]; !ok || !slices.Equal(got, want) {
		t.Fatalf("index[%q] = %+v (present=%v), want %+v", repository, got, ok, want)
	}
	if len(index) != 1 {
		t.Fatalf("index holds %d repositories, want only %q: a row without a repository and the no-project row are members of none", len(index), repository)
	}
}
