package identifier

import "testing"

const repositoryTestScope = "projects"

func TestNormalizeRepository(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		raw        string
		want       string
		idempotent bool
	}{
		{"scp", "git@github.com:Owner/Repo.git", "github.com/owner/repo", true},
		{"scp without user", "github.com:owner/repo", "github.com/owner/repo", true},
		{"https credentials and query", "https://user:secret@github.com/owner/repo.git?token=hidden#fragment", "github.com/owner/repo", true},
		{"ssh default port", "ssh://git@github.com:22/Owner/Repo.git/", "github.com/owner/repo", true},
		{"ssh custom port", "ssh://git@github.com:2222/owner/repo.git", "github.com:2222/owner/repo", true},
		// A single-label host/path identity is ambiguous with a relative local
		// path, so raw parsing does not re-accept it; key generation consumes it directly.
		{"ssh single label host", "ssh://git@gitbox/team/repo.git", "gitbox/team/repo", false},
		{"canonical host path", "github.com/owner/repo", "github.com/owner/repo", true},
		{"canonical host port path", "github.com:2222/owner/repo", "github.com:2222/owner/repo", true},
		{"git protocol", "git://github.com/owner/sub/repo.git", "github.com/owner/sub/repo", true},
		{"http", "http://example.com/owner/repo", "example.com/owner/repo", true},
		{"empty", "   ", "", false},
		{"file url", "file:///Users/jesse/git/evener", "", false},
		{"local path", "/Users/jesse/git/evener", "", false},
		{"relative path", "../owner/repo", "", false},
		{"windows drive path", "C:/Users/jesse/repo", "", false},
		{"windows drive backslash path", `C:\Users\jesse\repo`, "", false},
		{"unsupported scheme", "ftp://example.com/owner/repo", "", false},
		{"missing repository path", "https://github.com/owner", "", false},
		{"scp with too few path segments", "git@github.com:repo", "", false},
		{"host only", "https://github.com/", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeRepository(tc.raw); got != tc.want {
				t.Fatalf("NormalizeRepository(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if tc.idempotent {
				if got := NormalizeRepository(tc.want); got != tc.want {
					t.Fatalf("NormalizeRepository(%q) = %q, want idempotent %q", tc.want, got, tc.want)
				}
			}
		})
	}
}

func TestRepositoryProjectIDForScope(t *testing.T) {
	t.Parallel()
	scoped := func(repository string) string {
		return RepositoryProjectIDForScope(repository, repositoryTestScope)
	}
	first := scoped("https://github.com/Owner/Repo.git")
	second := scoped("git@github.com:owner/repo")
	if first != second {
		t.Fatalf("equivalent remotes produced different project IDs: %q != %q", first, second)
	}
	if canonical := scoped("github.com/owner/repo"); canonical != first {
		t.Fatalf("canonical identity produced %q, want %q", canonical, first)
	}
	if canonical := scoped("github.com:2222/owner/repo"); canonical != scoped("ssh://git@github.com:2222/owner/repo.git") {
		t.Fatalf("canonical host:port identity produced %q, want the URL's key", canonical)
	}
	if collision := scoped("https://github.com/2222/owner/repo"); collision == scoped("https://github.com:2222/owner/repo") {
		t.Fatalf("repository on port 2222 collided with a path under user 2222: %q", collision)
	}
	singleLabel := NormalizeRepository("ssh://git@gitbox/team/repo.git")
	if singleLabel != "gitbox/team/repo" {
		t.Fatalf("single-label repository normalized to %q", singleLabel)
	}
	if got, want := scoped(singleLabel), scoped("ssh://git@gitbox/team/repo.git"); got == "" || got != want {
		t.Fatalf("single-label repository key = %q, want %q", got, want)
	}
	if err := ValidateProjectID(RepositoryProjectIDForScope("github.com/owner/repo", "archived_projects")); err != nil {
		t.Fatalf("scoped RepositoryProjectIDForScope produced an invalid project ID: %v", err)
	}
	if RepositoryProjectIDForScope("github.com/owner/repo", "projects") == RepositoryProjectIDForScope("github.com/owner/repo", "archived_projects") {
		t.Fatal("scoped repository keys in projects and archived_projects must differ")
	}
	if err := ValidateProjectID(first); err != nil {
		t.Fatalf("RepositoryProjectIDForScope produced an invalid project ID %q: %v", first, err)
	}
	if got := scoped("https://github.com/owner/other.git"); got == first {
		t.Fatalf("different repositories share project ID %q", first)
	}
	if got := scoped("not a repository"); got != "" {
		t.Fatalf("RepositoryProjectIDForScope(invalid) = %q, want empty", got)
	}
}
