package hubcore

import (
	"cmp"
	"slices"
)

// RepositoryIndex resolves a normalized git repository to the host-local
// projects that share it. An entry is what a rail row coalesced by repository
// lists as its members, and what a project-wide action addresses: one member
// per (source, project key), local first, then by source, key and directory.
type RepositoryIndex map[string][]TreeProjectMember

// BuildRepositoryIndex indexes projects by TreeProject.Repository. A project
// that recorded no repository belongs to no entry, nor does the "no-project"
// catch-all: its key addresses no project, so it is a member of nothing.
func BuildRepositoryIndex(projects []TreeProject) RepositoryIndex {
	index := make(RepositoryIndex)
	seen := make(map[string]bool)
	for _, project := range projects {
		if project.Repository == "" || project.Key == "no-project" {
			continue
		}
		sources := project.Sources
		if len(sources) == 0 {
			sources = []string{""}
		}
		for _, source := range sources {
			identity := project.Repository + "\x00" + source + "\x00" + project.Key
			if seen[identity] {
				continue
			}
			seen[identity] = true
			index[project.Repository] = append(index[project.Repository], TreeProjectMember{
				Key: project.Key, Source: source, WorkingDir: project.WorkingDir,
			})
		}
	}
	for repository, members := range index {
		slices.SortStableFunc(members, func(a, b TreeProjectMember) int {
			if c := cmp.Compare(a.Source, b.Source); c != 0 {
				return c
			}
			if c := cmp.Compare(a.Key, b.Key); c != 0 {
				return c
			}
			return cmp.Compare(a.WorkingDir, b.WorkingDir)
		})
		index[repository] = members
	}
	return index
}
