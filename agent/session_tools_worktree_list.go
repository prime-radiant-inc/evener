package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/worktree"
)

// WorktreeListResult holds the paged results and metadata of a list operation.
type WorktreeListResult struct {
	Entries        []WorktreeListEntry
	Unmanaged      []WorktreeListEntry
	TotalEntries   int
	TotalUnmanaged int
	Truncated      bool
	NextOffset     int
}

// partitionWorktreeListEntries splits list's entries into the ones evener
// manages and the ones it merely found sitting under the managed root. The
// sidecar is the whole test (spec §6 "Metadata sidecar": a worktree without
// one is provenance-unknown). They are reported in separate sections because
// only a managed entry's name is an id the other operations accept — an
// unmanaged entry can be switched into and adopted by path, and nothing else.
func partitionWorktreeListEntries(entries []WorktreeListEntry) (managed, unmanaged []WorktreeListEntry) {
	for _, e := range entries {
		if e.HasMetadata {
			managed = append(managed, e)
			continue
		}
		unmanaged = append(unmanaged, e)
	}
	return managed, unmanaged
}

// worktreeUnmanagedEntryToMap renders an unmanaged worktree found under the
// managed root: deliberately id-less (no "name"), because evener has no claim
// on it and no operation takes it by name until it is adopted. Path is what
// adopt and switch accept; the lock/prunable state is what tells a reader
// whether someone else is living in it.
func worktreeUnmanagedEntryToMap(e WorktreeListEntry) map[string]any {
	return map[string]any{
		"path":            e.Path,
		"branch":          e.Branch,
		"current":         e.Current,
		"locked":          e.Locked,
		"lock_reason":     e.LockReason,
		"prunable":        e.Prunable,
		"prunable_reason": e.PrunableReason,
	}
}

const (
	// Page limits for the list operation.
	defaultWorktreeListLimit = 15
	maxWorktreeListLimit     = 15
	// Digest caps for the list message: the most items the one-line summary
	// names before folding the rest into "; and N more".
	maxSummaryItemsUnpaged = 10
	maxSummaryItemsPaged   = 5
)

// cappedJoin renders the digest of a list: up to maxItems items, one string
// each, joined with "; ". When the list is longer, the digest keeps the first
// maxItems and closes with "; and N more" so a truncated digest still tells
// the reader how much was elided.
func cappedJoin[T any](items []T, maxItems int, render func(T) string) string {
	capped := len(items) > maxItems
	limit := min(len(items), maxItems)
	parts := make([]string, limit)
	for i := range parts {
		parts[i] = render(items[i])
	}
	joined := strings.Join(parts, "; ")
	if capped {
		joined += fmt.Sprintf("; and %d more", len(items)-maxItems)
	}
	return joined
}

// worktreeUnmanagedItem renders one unmanaged worktree for the list digest:
// path and branch, with a branchless lane shown as detached.
func worktreeUnmanagedItem(e WorktreeListEntry) string {
	branch := e.Branch
	if branch == "" {
		branch = "detached HEAD"
	}
	return fmt.Sprintf("%s (%s)", e.Path, branch)
}

// worktreeUnmanagedSummary renders the unmanaged section's digest, naming the
// operation that converts one and stating exactly how far evener's hands-off
// treatment goes meanwhile — the two facts a reader needs to act. The digest
// promises only what remove step 5 delivers: an unmanaged worktree is never
// pruned, and never removed unless the caller passes force.
func worktreeUnmanagedSummary(unmanaged []WorktreeListEntry) string {
	if len(unmanaged) == 0 {
		return ""
	}
	joined := cappedJoin(unmanaged, maxSummaryItemsUnpaged, worktreeUnmanagedItem)
	return fmt.Sprintf(
		" %d unmanaged worktree(s) under the managed root, which evener never prunes and never removes without force — use manage_worktree adopt with the path to take one over: %s.",
		len(unmanaged), joined)
}

// worktreeUnmanagedSummaryPaged renders the same digest for a paged list,
// naming the items on this page against the section total.
func worktreeUnmanagedSummaryPaged(unmanaged []WorktreeListEntry, totalUnmanaged int) string {
	if totalUnmanaged == 0 {
		return ""
	}
	if len(unmanaged) == 0 {
		return fmt.Sprintf(" 0 of %d unmanaged worktree(s) under the managed root.", totalUnmanaged)
	}
	joined := cappedJoin(unmanaged, maxSummaryItemsPaged, worktreeUnmanagedItem)
	return fmt.Sprintf(
		" %d of %d unmanaged worktree(s) under the managed root, which evener never prunes and never removes without force — use manage_worktree adopt with the path to take one over: %s.",
		len(unmanaged), totalUnmanaged, joined)
}

// worktreeManagedItem renders one managed lane for the list digest: name,
// commits ahead, dirty state, and merge state — the facts that tell a reader
// whether the lane still holds work.
func worktreeManagedItem(e WorktreeListEntry) string {
	ahead := fmt.Sprintf("%d ahead", e.AheadCommits)
	if e.AheadUnknown {
		ahead = "ahead unknown"
	}
	state := "clean"
	switch {
	case e.DirtyUnknown:
		state = "dirty unknown"
	case e.Dirty:
		state = "dirty"
	}
	merged := "unmerged"
	if e.Merged {
		merged = "merged"
	}
	return fmt.Sprintf("%s (%s, %s, %s)", e.Name, ahead, state, merged)
}

// worktreeListSummary builds the human-readable list message: a count plus a
// one-line-per-lane digest (name, commits ahead, dirty/clean, merged) so a
// model that reads only the result message — not the structured entries array —
// still learns which lanes have work. A live ergonomics run showed a strong
// model shell out to `git log` per lane when the message was a bare count.
//
// A lane whose state could not be read says so. Rendering its zero values would
// describe it as empty and clean, which is the description a model acts on by
// discarding it.
//
// Unmanaged worktrees found under the managed root are appended as their own
// labeled clause rather than folded into the count, so a reader never mistakes
// one for a lane evener will clean up.
func worktreeListSummary(entries, unmanaged []WorktreeListEntry) string {
	return worktreeListSummaryPagedWithTotals(entries, unmanaged, false, 0, len(entries), len(unmanaged))
}

func worktreeListSummaryPagedWithTotals(entries, unmanaged []WorktreeListEntry, truncated bool, nextOffset, totalEntries, totalUnmanaged int) string {
	paged := truncated || nextOffset > 0 || totalEntries != len(entries) || totalUnmanaged != len(unmanaged)
	msg := ""
	if !paged {
		if len(entries) == 0 {
			msg = "0 managed worktree(s)." + worktreeUnmanagedSummary(unmanaged)
		} else {
			joined := cappedJoin(entries, maxSummaryItemsUnpaged, worktreeManagedItem)
			msg = fmt.Sprintf("%d managed worktree(s): %s.", len(entries), joined) + worktreeUnmanagedSummary(unmanaged)
		}
	} else {
		if len(entries) == 0 {
			msg = fmt.Sprintf("0 of %d managed worktree(s).", totalEntries) + worktreeUnmanagedSummaryPaged(unmanaged, totalUnmanaged)
		} else {
			joined := cappedJoin(entries, maxSummaryItemsPaged, worktreeManagedItem)
			msg = fmt.Sprintf("%d of %d managed worktree(s): %s.", len(entries), totalEntries, joined) + worktreeUnmanagedSummaryPaged(unmanaged, totalUnmanaged)
		}
		if truncated {
			msg += fmt.Sprintf(" (offset=%d for next page)", nextOffset)
		}
	}
	return msg
}

// worktreeListEntryToMap renders a WorktreeListEntry into the tool result
// shape (spec §5 list step 3).
func worktreeListEntryToMap(e WorktreeListEntry) map[string]any {
	return map[string]any{
		"name":                 e.Name,
		"path":                 e.Path,
		"branch":               e.Branch,
		"current":              e.Current,
		"locked":               e.Locked,
		"lock_reason":          e.LockReason,
		"prunable":             e.Prunable,
		"prunable_reason":      e.PrunableReason,
		"has_metadata":         e.HasMetadata,
		"creator_session":      e.CreatorSession,
		"delegate_id":          e.DelegateID,
		"created_at":           e.CreatedAt,
		"age_seconds":          e.AgeSeconds,
		"dirty":                e.Dirty,
		"dirty_unknown":        e.DirtyUnknown,
		"base_sha":             e.BaseSHA,
		"ahead_commits":        e.AheadCommits,
		"ahead_unknown":        e.AheadUnknown,
		"merge_target":         e.MergeTarget,
		"merged":               e.Merged,
		"merged_arm":           e.MergedArm,
		"merge_target_unknown": e.MergeTargetUnknown,
	}
}

// worktreePruneEntryToMap renders a WorktreePruneEntry into the tool result
// shape (spec §5 prune's report shape).
func worktreePruneEntryToMap(e WorktreePruneEntry) map[string]any {
	return map[string]any{
		"name":             e.Name,
		"path":             e.Path,
		"worktree_removed": e.WorktreeRemoved,
		"branch_removed":   e.BranchRemoved,
		"sidecar_removed":  e.SidecarRemoved,
		"reason":           e.Reason,
	}
}

// worktreePruneEntryMaps renders a prune report list into its tool result
// shape.
func worktreePruneEntryMaps(es []WorktreePruneEntry) []map[string]any {
	out := make([]map[string]any, len(es))
	for i, e := range es {
		out[i] = worktreePruneEntryToMap(e)
	}
	return out
}

// worktreeList performs the list operation (spec §5 list, all three steps):
// enumerate managed worktrees from `git worktree list --porcelain` (never
// running `git worktree prune`), filter with the same prefix-collision-safe,
// symlink-canonicalized comparison remove/switch use, and report each with
// its lock/prunable state plus disposal-relevant staleness pulled from the
// metadata sidecar and cheap git queries.
func (s *Session) worktreeList(ctx context.Context, pagination ...int) (WorktreeListResult, error) {
	// list is read-only, so it is the one operation allowed to resolve the
	// project from a live restore root when the session's own anchor is gone
	// (issue #4671): the lanes that still exist are still enumerated, and the
	// dead lane is simply absent from git's registry (or reported prunable when
	// only its directory was removed).
	st, err := s.worktreeLifecyclePrelude("list", true)
	if err != nil {
		return WorktreeListResult{}, err
	}
	run, done, err := s.worktreeControlRun(ctx, st.mainRepoRoot)
	if err != nil {
		return WorktreeListResult{}, err
	}
	defer done()

	// Step 1: `git worktree list --porcelain` — never `git worktree prune`.
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return WorktreeListResult{}, fmt.Errorf("manage_worktree list: listing worktrees: %w", err)
	}

	// Step 2: filter to evener-managed worktrees, canonicalized comparison.
	projectDir := filepath.Join(st.worktreeRoot, st.project.ID)
	metaDir := metaDirForProject(projectDir)
	managedPorcelain := managedPorcelainEntries(worktree.ParsePorcelain(out), projectDir)

	totalManaged := 0
	totalUnmanaged := 0
	hasMetaList := make([]bool, len(managedPorcelain))
	sidecars := make([]worktree.Sidecar, len(managedPorcelain))

	for i, e := range managedPorcelain {
		if sc, scErr := worktree.ReadSidecar(metaDir, e.Name); scErr == nil {
			hasMetaList[i] = true
			sidecars[i] = sc
			totalManaged++
		} else {
			totalUnmanaged++
		}
	}

	limit := defaultWorktreeListLimit
	offset := 0
	if len(pagination) > 0 && pagination[0] > 0 {
		limit = pagination[0]
	}
	if limit > maxWorktreeListLimit {
		limit = maxWorktreeListLimit
	}
	if len(pagination) > 1 && pagination[1] > 0 {
		offset = pagination[1]
	}

	var page []managedEntry
	truncated := false
	nextOffset := 0

	totalItems := len(managedPorcelain)
	if offset < totalItems {
		remaining := totalItems - offset
		take := min(limit, remaining)
		page = managedPorcelain[offset : offset+take]
		if remaining > take {
			truncated = true
			nextOffset = offset + take
		}
	}

	activeRoot := filepath.Clean(st.env.WorkingDirectory())
	now := s.sclock().Now()

	// Step 3: build one structured entry per worktree on the sliced page.
	entries := make([]WorktreeListEntry, 0, len(page))
	unmanaged := make([]WorktreeListEntry, 0)
	for pageIdx, e := range page {
		origIdx := offset + pageIdx
		entry := WorktreeListEntry{
			Name:           e.Name,
			Path:           e.Path,
			Branch:         strings.TrimPrefix(e.Branch, "refs/heads/"),
			Current:        filepath.Clean(e.Path) == activeRoot,
			Locked:         e.Locked,
			LockReason:     e.LockReason,
			Prunable:       e.Prunable,
			PrunableReason: e.PrunableReason,
		}

		if hasMetaList[origIdx] {
			sc := sidecars[origIdx]
			entry.HasMetadata = true
			entry.CreatorSession = sc.CreatorSession
			entry.DelegateID = sc.DelegateID
			entry.CreatedAt = sc.CreatedAt
			entry.BaseSHA = sc.BaseSHA
			entry.MergeTarget = sc.MergeTarget
			if created, perr := time.Parse(time.RFC3339, sc.CreatedAt); perr == nil {
				entry.AgeSeconds = now.Sub(created).Seconds()
			}
		}

		// Cheap git queries: best-effort, only run for the sliced page when the
		// worktree directory actually exists (a `prunable` entry's directory
		// is momentarily or permanently absent — spec §5 list step 1).
		if _, statErr := os.Stat(e.Path); statErr == nil {
			if clean, _, cErr := worktree.CleanTree(run, e.Path); cErr == nil {
				entry.Dirty = !clean
			} else {
				entry.DirtyUnknown = true
			}
			// A sidecar with no base SHA — an adopt that could not compute a
			// merge base — cannot answer "how far ahead"; saying so beats
			// rendering the zero value as a confident 0.
			if entry.HasMetadata && entry.BaseSHA == "" {
				entry.AheadUnknown = true
			}
			if entry.HasMetadata && entry.BaseSHA != "" {
				// A checked-out lane branch is HEAD; naming it would only judge
				// the same commit twice.
				laneBranch := sidecars[origIdx].BranchOrName()
				if entry.Branch == laneBranch {
					laneBranch = ""
				}
				if n, _, ok := laneAheadCount(run, e.Path, entry.BaseSHA, laneBranch); ok {
					entry.AheadCommits = n
				} else {
					entry.AheadUnknown = true
				}
				// A failed merge read leaves Merged false, which reads as
				// "unmerged" — the direction that keeps the lane rather than
				// inviting its removal, so it needs no unknown marker.
				if merged, err := laneMerged(run, e.Path, laneBranch, entry.BaseSHA, entry.MergeTarget); err == nil {
					entry.Merged = merged.Merged
					entry.MergedArm = merged.Arm
					entry.MergeTargetUnknown = merged.TargetUnknown
				}
			}
		}

		if entry.HasMetadata {
			entries = append(entries, entry)
		} else {
			unmanaged = append(unmanaged, entry)
		}
	}

	return WorktreeListResult{
		Entries:        entries,
		Unmanaged:      unmanaged,
		TotalEntries:   totalManaged,
		TotalUnmanaged: totalUnmanaged,
		Truncated:      truncated,
		NextOffset:     nextOffset,
	}, nil
}

// laneMerged reports whether the commits a lane holds past its base, at HEAD and
// on branch when one is named, are all merged into mergeTarget. An unmerged tip
// decides the result. A tip at the base holds nothing to merge: the base is
// trivially an ancestor of the target, which is no evidence of a merge, so a
// lane with no commits reads as not merged.
func laneMerged(run worktree.GitRunner, lanePath, branch, baseSHA, mergeTarget string) (worktree.MergedResult, error) {
	head, err := run("-C", lanePath, "rev-parse", "HEAD")
	if err != nil {
		return worktree.MergedResult{}, err
	}
	tips := []string{strings.TrimSpace(head)}
	if branch != "" {
		tip, exists, err := laneBranchTip(run, branch)
		if err != nil {
			return worktree.MergedResult{}, err
		}
		if exists {
			tips = append(tips, tip)
		}
	}
	var result worktree.MergedResult
	for _, tip := range tips {
		if tip == baseSHA {
			continue
		}
		result, err = worktree.Merged(run, tip, mergeTarget, baseSHA)
		if err != nil || !result.Merged {
			return result, err
		}
	}
	return result, nil
}
