package identifier

import (
	"testing"
)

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
		{"hosted forge ignores account", "alice@github.com:Owner/Repo.git", "github.com/owner/repo"},
		{"hosted forge absolute scp folds", "git@github.com:/Owner/Repo.git", "github.com/owner/repo"},
		{"ssh single label host absolute", "ssh://git@gitbox/team/repo.git", "gitbox//team/repo"},
		{"custom host preserves absolute path case", "ssh://git@git.example.com/Team/Repo.git", "git.example.com//Team/Repo"},
		{"custom host preserves home path case", "git.example.com:Team/Repo.git", "git.example.com/~/Team/Repo"},
		{"generic absolute scp", "git@code.example.com:/repos/tool.git", "code.example.com//repos/tool"},
		{"generic home-relative scp", "git@code.example.com:repos/tool.git", "git@code.example.com/~/repos/tool"},
		{"generic absolute ssh url", "ssh://git@code.example.com/repos/tool.git", "code.example.com//repos/tool"},
		{"generic home-relative ssh url", "ssh://git@code.example.com/~/repos/tool.git", "git@code.example.com/~/repos/tool"},
		{"userless generic home-relative scp", "code.example.com:repos/tool.git", "code.example.com/~/repos/tool"},
		{"generic home-relative keeps account", "alice@gitbox.example:repos/tool.git", "alice@gitbox.example/~/repos/tool"},
		{"generic home-relative single segment", "git@git.example:tool.git", "git@git.example/~/tool"},
		{"generic home-relative single segment ssh url", "ssh://git@git.example/~/tool.git", "git@git.example/~/tool"},
		{"generic absolute single segment", "git@git.example:/srv.git", "git.example//srv"},
		{"generic short host absolute scp", "gitbox:/srv/git/tool.git", "gitbox//srv/git/tool"},
		{"generic home-relative ssh url keeps account", "ssh://alice@gitbox.example/~/repos/tool.git", "alice@gitbox.example/~/repos/tool"},
		{"generic absolute path ignores account", "alice@code.example.com:/repos/tool.git", "code.example.com//repos/tool"},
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
		{"invalid port", "ssh://git@github.com:group/repo.git", ""},
		{"scp with too few path segments", "git@github.com:repo", ""},
		{"userless scp with a credential in the path", "github.com:token@host/owner/repo.git", ""},
		{"external transport helper command", "ext::sh -c curl -s https://example.com/?token=SECRET", ""},
		{"external transport file descriptor", "fd::17", ""},
		{"external transport punctuated helper name", "helper.v2-test::sh -c 'git-upload-pack /srv/git/tool' --token SECRET", ""},
		{"external transport digit-leading helper name", "1off::sh -c 'git-upload-pack /srv/git/tool' --token SECRET", ""},
		{"host only", "https://github.com/", ""},
		{"localhost ssh url", "ssh://git@localhost:2222/srv/git/project.git", ""},
		{"localhost scp", "git@localhost:repos/tool.git", ""},
		{"loopback ipv4 https", "https://127.0.0.1/owner/repo.git", ""},
		{"loopback ipv4 scp", "git@127.0.0.1:/srv/git/tool.git", ""},
		{"loopback ipv6 ssh", "ssh://git@[::1]/owner/repo.git", ""},
		{"bracketed loopback in scp-like syntax", "git@[::1]:repos/tool.git", ""},
		{"bracketed ipv6 host in scp-like syntax", "git@[2001:db8::1]:repos/tool.git", "git@2001:db8::1/~/repos/tool"},
		{"bracketed name is not an ipv6 host", "git@[gitbox.example]:owner/repo.git", ""},
		{"unterminated bracket", "git@[2001:db8::1:owner/repo.git", ""},
		{"closing bracket without an opening one", "git@gitbox.example]:owner/repo.git", ""},
		{"brackets in the repository path", "git@gitbox.example:[archive]/tool.git", "git@gitbox.example/~/[archive]/tool"},
		{"query token", "git@gitbox.example:owner/repo.git?token=x", "git@gitbox.example/~/owner/repo"},
		{"fragment token", "git@gitbox.example:owner/repo.git#token=x", "git@gitbox.example/~/owner/repo"},
		{"clean twin", "git@gitbox.example:owner/repo.git", "git@gitbox.example/~/owner/repo"},
		{"opaque https authority", "https:token@github.com/owner/repo.git", ""},
		{"empty https authority", "https:///token@github.com/owner/repo.git", ""},
		{"ssh url localhost trailing dot", "ssh://localhost./srv/repo.git", ""},
		{"scp loopback ipv4 trailing dot", "git@127.0.0.1.:srv/repo.git", ""},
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
	scopedRaw := func(raw string) string {
		return scoped(NormalizeRepository(raw))
	}
	first := scopedRaw("https://github.com/Owner/Repo.git")
	second := scopedRaw("git@github.com:owner/repo")
	if first == "" || first != second {
		t.Fatalf("equivalent remotes produced different project IDs: %q != %q", first, second)
	}
	if canonical := scoped("github.com/owner/repo"); canonical != first {
		t.Fatalf("canonical identity produced %q, want %q", canonical, first)
	}
	subgroupSCP := "gitlab.com:group/subgroup/repo.git"
	subgroupHTTPS := "https://gitlab.com/group/subgroup/repo.git"
	if got, want := scopedRaw(subgroupSCP), scopedRaw(subgroupHTTPS); got == "" || got != want {
		t.Fatalf("subgroup scp key = %q, want HTTPS key %q", got, want)
	}
	customPort := "ssh://git@github.com:2222/owner/repo.git"
	if normalized := NormalizeRepository(customPort); normalized != "github.com:2222/owner/repo" || scoped(normalized) != scopedRaw(customPort) {
		t.Fatalf("custom port normalized to %q; key mismatch", normalized)
	}
	if collision := scopedRaw("https://github.com/2222/owner/repo"); collision == scopedRaw("https://github.com:2222/owner/repo") {
		t.Fatalf("repository on port 2222 collided with a path under user 2222: %q", collision)
	}
	singleLabel := NormalizeRepository("ssh://git@gitbox/team/repo.git")
	if singleLabel != "gitbox//team/repo" {
		t.Fatalf("single-label repository normalized to %q", singleLabel)
	}
	if got, want := scoped(singleLabel), scopedRaw("ssh://git@gitbox/team/repo.git"); got == "" || got != want {
		t.Fatalf("single-label repository key = %q, want %q", got, want)
	}
	if scopedRaw("git.example.com:Team/Repo.git") == scopedRaw("git.example.com:team/repo.git") {
		t.Fatal("case-sensitive server paths differing only by case must not share a key")
	}
	absolutePath := NormalizeRepository("git@code.example.com:/repos/tool.git")
	relativePath := NormalizeRepository("git@code.example.com:repos/tool.git")
	if absolutePath == "" || relativePath == "" || scoped(absolutePath) == scoped(relativePath) {
		t.Fatalf("absolute %q and home-relative %q generic SSH paths must stay distinct", absolutePath, relativePath)
	}
	if scoped(absolutePath) != scopedRaw("ssh://git@code.example.com/repos/tool.git") {
		t.Fatal("absolute scp and ssh URL spellings must share a key on generic servers")
	}
	if scoped(relativePath) != scopedRaw("ssh://git@code.example.com/~/repos/tool.git") {
		t.Fatal("home-relative scp and ssh URL spellings must share a key on generic servers")
	}
	alice := scopedRaw("alice@gitbox.example:repos/tool.git")
	bob := scopedRaw("bob@gitbox.example:repos/tool.git")
	if alice == "" || bob == "" || alice == bob {
		t.Fatalf("different generic SSH accounts must not share a key: %q vs %q", alice, bob)
	}
	if alice != scopedRaw("ssh://alice@gitbox.example/~/repos/tool.git") {
		t.Fatal("same generic SSH account's scp and ssh URL spellings must share a key")
	}
	singleSegment := scopedRaw("git@git.example:tool.git")
	if singleSegment == "" || singleSegment != scopedRaw("ssh://git@git.example/~/tool.git") {
		t.Fatalf("single-segment generic SSH repository keys did not match: %q", singleSegment)
	}
	if scopedRaw("alice@github.com:owner/repo.git") != scopedRaw("https://github.com/owner/repo.git") {
		t.Fatal("hosted forge origins must group regardless of SSH account or spelling")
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
	if got := scopedRaw("https://github.com/owner/other.git"); got == first {
		t.Fatalf("different repositories share project ID %q", first)
	}
	if got := scoped(NormalizeRepository("not a repository")); got != "" {
		t.Fatalf("RepositoryProjectIDForScope(invalid identity) = %q, want empty", got)
	}
	if got := scopedRaw("ssh://git@localhost:2222/srv/git/project.git"); got != "" {
		t.Fatalf("loopback repository identity = %q, want empty", got)
	}
}

func TestSourceProjectIDForScope(t *testing.T) {
	t.Parallel()
	directoryKey := ProjectFromCanonicalPath("/work").ID
	key := SourceProjectIDForScope(directoryKey, []string{"host-a"}, repositoryTestScope)
	if err := ValidateProjectID(key); err != nil {
		t.Fatalf("SourceProjectIDForScope produced an invalid project ID %q: %v", key, err)
	}
	if key == directoryKey {
		t.Fatal("a source-scoped key must differ from the bare directory key")
	}
	for scopedBy, other := range map[string]string{
		"another source":      SourceProjectIDForScope(directoryKey, []string{"host-b"}, repositoryTestScope),
		"another catalog":     SourceProjectIDForScope(directoryKey, []string{"host-a"}, "archived_projects"),
		"another directory":   SourceProjectIDForScope(ProjectFromCanonicalPath("/other").ID, []string{"host-a"}, repositoryTestScope),
		"a repository":        RepositoryProjectIDForScope("github.com/owner/repo", repositoryTestScope+"\x00"+directoryKey),
		"a repository itself": RepositoryProjectIDForScope("github.com/owner/repo", repositoryTestScope),
	} {
		if other == key {
			t.Fatalf("source-scoped key %q collides with one scoped by %s", key, scopedBy)
		}
	}
}
