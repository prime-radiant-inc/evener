package identifier

import "testing"

func TestNormalizeRepository(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"scp", "git@github.com:Owner/Repo.git", "github.com/owner/repo"},
		{"scp without user", "github.com:owner/repo", "github.com/owner/repo"},
		{"https credentials and query", "https://user:secret@github.com/owner/repo.git?token=hidden#fragment", "github.com/owner/repo"},
		{"ssh default port", "ssh://git@github.com:22/Owner/Repo.git/", "github.com/owner/repo"},
		{"ssh custom port", "ssh://git@github.com:2222/owner/repo.git", "github.com:2222/owner/repo"},
		{"canonical host path", "github.com/owner/repo", "github.com/owner/repo"},
		{"canonical host port path", "github.com:2222/owner/repo", "github.com:2222/owner/repo"},
		{"git protocol", "git://github.com/owner/sub/repo.git", "github.com/owner/sub/repo"},
		{"http", "http://example.com/owner/repo", "example.com/owner/repo"},
		{"empty", "   ", ""},
		{"file url", "file:///Users/jesse/git/evener", ""},
		{"local path", "/Users/jesse/git/evener", ""},
		{"relative path", "../owner/repo", ""},
		{"windows drive path", "C:/Users/jesse/repo", ""},
		{"windows drive backslash path", `C:\Users\jesse\repo`, ""},
		{"unsupported scheme", "ftp://example.com/owner/repo", ""},
		{"missing repository path", "https://github.com/owner", ""},
		{"scp with too few path segments", "git@github.com:repo", ""},
		{"host only", "https://github.com/", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeRepository(tc.raw); got != tc.want {
				t.Fatalf("NormalizeRepository(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if tc.want != "" {
				if got := NormalizeRepository(tc.want); got != tc.want {
					t.Fatalf("NormalizeRepository(%q) = %q, want idempotent %q", tc.want, got, tc.want)
				}
			}
		})
	}
}

func TestRepositoryProjectID(t *testing.T) {
	t.Parallel()
	first := RepositoryProjectID("https://github.com/Owner/Repo.git")
	second := RepositoryProjectID("git@github.com:owner/repo")
	if first != second {
		t.Fatalf("equivalent remotes produced different project IDs: %q != %q", first, second)
	}
	if canonical := RepositoryProjectID("github.com/owner/repo"); canonical != first {
		t.Fatalf("canonical identity produced %q, want %q", canonical, first)
	}
	if canonical := RepositoryProjectID("github.com:2222/owner/repo"); canonical != RepositoryProjectID("ssh://git@github.com:2222/owner/repo.git") {
		t.Fatalf("canonical host:port identity produced %q, want the URL's key", canonical)
	}
	if collision := RepositoryProjectID("https://github.com/2222/owner/repo"); collision == RepositoryProjectID("https://github.com:2222/owner/repo") {
		t.Fatalf("repository on port 2222 collided with a path under user 2222: %q", collision)
	}
	if err := ValidateProjectID(RepositoryProjectIDForScope("github.com/owner/repo", "archived_projects")); err != nil {
		t.Fatalf("scoped RepositoryProjectIDForScope produced an invalid project ID: %v", err)
	}
	if RepositoryProjectIDForScope("github.com/owner/repo", "projects") == RepositoryProjectIDForScope("github.com/owner/repo", "archived_projects") {
		t.Fatal("scoped repository keys in projects and archived_projects must differ")
	}
	if err := ValidateProjectID(first); err != nil {
		t.Fatalf("RepositoryProjectID produced an invalid project ID %q: %v", first, err)
	}
	if got := RepositoryProjectID("https://github.com/owner/other.git"); got == first {
		t.Fatalf("different repositories share project ID %q", first)
	}
	if got := RepositoryProjectID("not a repository"); got != "" {
		t.Fatalf("RepositoryProjectID(invalid) = %q, want empty", got)
	}
}
