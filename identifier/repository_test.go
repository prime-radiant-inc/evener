package identifier

import "testing"

const repositoryTestScope = "projects"

func TestNormalizeRepository(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"scp", "git@github.com:Owner/Repo.git", "github.com/owner/repo"},
		{"scp without user", "github.com:owner/repo", "github.com/owner/repo"},
		{"scp subgroup", "gitlab.com:group/subgroup/repo.git", "gitlab.com/group/subgroup/repo"},
		{"https credentials and query", "https://user:secret@github.com/owner/repo.git?token=hidden#fragment", "github.com/owner/repo"},
		{"ssh default port", "ssh://git@github.com:22/Owner/Repo.git/", "github.com/owner/repo"},
		{"ssh custom port", "ssh://git@github.com:2222/owner/repo.git", "github.com:2222/owner/repo"},
		{"ssh single label host", "ssh://git@gitbox/team/repo.git", "gitbox//team/repo"},
		{"custom host preserves path case", "ssh://git@git.example.com/Team/Repo.git", "git.example.com//Team/Repo"},
		{"custom scp preserves path case", "git.example.com:Team/Repo.git", "git.example.com/~/Team/Repo"},
		{"generic absolute scp", "git@code.example.com:/repos/tool.git", "code.example.com//repos/tool"},
		{"generic home-relative scp", "git@code.example.com:repos/tool.git", "code.example.com/~/repos/tool"},
		{"generic absolute ssh url", "ssh://git@code.example.com/repos/tool.git", "code.example.com//repos/tool"},
		{"generic home-relative ssh url", "ssh://git@code.example.com/~/repos/tool.git", "code.example.com/~/repos/tool"},
		{"hosted forge absolute scp folds", "git@github.com:/Owner/Repo.git", "github.com/owner/repo"},
		{"git protocol", "git://github.com/owner/sub/repo.git", "github.com/owner/sub/repo"},
		{"http", "http://example.com/owner/repo", "example.com/owner/repo"},
		{"empty", "   ", ""},
		{"file url", "file:///Users/jesse/git/evener", ""},
		{"local path", "/Users/jesse/git/evener", ""},
		{"relative path", "../owner/repo", ""},
		{"bare relative path", "github.com/owner/repo", ""},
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
	subgroupSCP := "gitlab.com:group/subgroup/repo.git"
	subgroupHTTPS := "https://gitlab.com/group/subgroup/repo.git"
	if got, want := scoped(subgroupSCP), scoped(subgroupHTTPS); got == "" || got != want {
		t.Fatalf("subgroup scp key = %q, want HTTPS key %q", got, want)
	}
	customPort := "ssh://git@github.com:2222/owner/repo.git"
	customPortIdentity := NormalizeRepository(customPort)
	if canonical := scoped("github.com:2222/owner/repo"); canonical != scoped(customPort) {
		t.Fatalf("canonical host:port identity produced %q, want the URL's key", canonical)
	}
	if scoped(customPortIdentity) != scoped(customPort) {
		t.Fatalf("normalized identity %q produced a different key than its remote", customPortIdentity)
	}
	if collision := scoped("https://github.com/2222/owner/repo"); collision == scoped("https://github.com:2222/owner/repo") {
		t.Fatalf("repository on port 2222 collided with a path under user 2222: %q", collision)
	}
	singleLabel := NormalizeRepository("ssh://git@gitbox/team/repo.git")
	if singleLabel != "gitbox//team/repo" {
		t.Fatalf("single-label repository normalized to %q", singleLabel)
	}
	if got, want := scoped(singleLabel), scoped("ssh://git@gitbox/team/repo.git"); got == "" || got != want {
		t.Fatalf("single-label repository key = %q, want %q", got, want)
	}
	if scoped("git.example.com/Team/Repo") == scoped("git.example.com/team/repo") {
		t.Fatal("case-sensitive server paths differing only by case must not share a key")
	}
	absolutePath := NormalizeRepository("git@code.example.com:/repos/tool.git")
	relativePath := NormalizeRepository("git@code.example.com:repos/tool.git")
	if absolutePath == "" || relativePath == "" || scoped(absolutePath) == scoped(relativePath) {
		t.Fatalf("absolute %q and home-relative %q generic SSH paths must stay distinct", absolutePath, relativePath)
	}
	if scoped(absolutePath) != scoped("ssh://git@code.example.com/repos/tool.git") {
		t.Fatal("absolute scp and ssh URL spellings must share a key on generic servers")
	}
	if scoped(relativePath) != scoped("ssh://git@code.example.com/~/repos/tool.git") {
		t.Fatal("home-relative scp and ssh URL spellings must share a key on generic servers")
	}
	if scoped("git@github.com:/Owner/Repo.git") != scoped("https://github.com/owner/repo.git") {
		t.Fatal("absolute scp and HTTPS spellings must share a key on hosted forges")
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
