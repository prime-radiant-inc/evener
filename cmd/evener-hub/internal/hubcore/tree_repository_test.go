package hubcore

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func TestBuildTreeClearsRepositoryWhenSessionsInOneDirectoryDisagree(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	resolved := map[string]identifier.Project{
		"/local/checkout": {ID: "local-checkout-0123456789", CanonicalPath: "/local/checkout"},
	}
	metas := []schema.SessionMeta{
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/checkout", GitOriginURL: "git@github.com:owner/old.git"},
		},
		{
			ID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/local/checkout", GitOriginURL: "git@github.com:owner/new.git"},
		},
	}
	tree := BuildTreeAt(metas, nil, nil, now, resolved)
	if len(tree.Projects) != 1 {
		t.Fatalf("active projects = %d, want one directory project", len(tree.Projects))
	}
	if got := tree.Projects[0].Repository; got != "" {
		t.Fatalf("conflicting origins produced repository %q, want empty", got)
	}
}

func TestBuildTreeRecordsNormalizedProjectRepository(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	resolved := map[string]identifier.Project{
		"/local/checkout": {ID: "local-checkout-0123456789", CanonicalPath: "/local/checkout"},
	}
	metas := []schema.SessionMeta{
		{
			ID:        "01ARZ3NDEKTSV4RRFFQ69G5FAV",
			CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{
				WorkingDir:   "/local/checkout",
				GitOriginURL: "git@github.com:Owner/Repo.git",
			},
		},
		{
			ID:        "other-01ARZ3NDEKTSV4RRFFQ69G5FAW",
			CreatedAt: now, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{
				WorkingDir:   "/other/project",
				GitOriginURL: "git@github.com:other/project.git",
			},
		},
	}
	tree := BuildTreeAt(metas, nil, nil, now, resolved)
	if len(tree.Projects) != 2 {
		t.Fatalf("active projects = %d, want 2", len(tree.Projects))
	}
	byKey := map[string]TreeProject{}
	for _, project := range tree.Projects {
		byKey[project.Key] = project
	}
	if got := byKey["local-checkout-0123456789"].Repository; got != "github.com/owner/repo" {
		t.Fatalf("local project repository = %q, want normalized origin", got)
	}
	if got := byKey["no-project"].Repository; got != "github.com/other/project" {
		t.Fatalf("unresolved project repository = %q, want normalized origin", got)
	}
}
