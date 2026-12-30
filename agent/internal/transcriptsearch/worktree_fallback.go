package transcriptsearch

import (
	"path/filepath"
	"strings"

	"primeradiant.com/evener/identifier"
)

// inRepoWorktreeProject answers the label an IN-REPOSITORY worktree path spells.
// It is matched against the path's spelling, never against anything on disk, so
// its callers must have established that the path is meaningful on its own.
//
// It is one function because it is one rule asked in two places, and the two
// answers must not drift: the worktree fallback asks it for a state-dir row, and
// projectName asks it for a surviving ordinary directory that has no Git root of
// its own. A worktree directory whose Git metadata and whose enclosing
// repository's Git metadata are both gone is still the repository's worktree as
// far as the record shows, and its leaf is a lane name, not a project.
//
// isWorktree reports that a marker matched at all, including when the prefix
// before it has no usable basename: the path IS a worktree path, so the caller
// must not fall through to a basename that is a lane name.
//
// moreMarkers spell worktree directories besides the well-known ones.
func inRepoWorktreeProject(clean string, moreMarkers ...string) (name string, isWorktree bool) {
	sep := string(filepath.Separator)
	for _, marker := range append([]string{
		sep + ".claude" + sep + "worktrees" + sep,
		sep + ".git" + sep + "worktrees" + sep,
		sep + ".worktrees" + sep,
		sep + ".evener" + sep + "worktrees" + sep,
	}, moreMarkers...) {
		if repoDir, _, ok := strings.Cut(clean, marker); ok {
			if base := filepath.Base(repoDir); base != "" && base != "." && base != sep {
				return base, true
			}
			return "", true
		}
	}
	if repoDir, ok := strings.CutSuffix(clean, sep+".worktrees"); ok {
		return filepath.Base(repoDir), true
	}
	return "", false
}

// worktreePathFallback answers a state worktree's project label. It evaluates
// every candidate interpretation of the evidence independently and returns the
// strongest: returning on the first structural match would let a candidate that
// is rejected take the still-valid evidence down with it.
//
// Evidence, strongest first:
//
//  1. the project ID recorded in a managed lane's own path — outlives the
//     checkout, and filters every weaker candidate by project identity
//  2. the worktree owner's metadata: its saved origin, then its restore root
//  3. the verified parent row's saved origin, then its resolved checkout
//  4. a sibling session's saved origin, then its resolved main checkout
//  5. the path's own basename, which says nothing about projects
//
// A candidate that is absent, unreadable or refused is NO evidence: it neither
// answers nor vetoes the others. Only a candidate that positively names a
// different project than the lane's recorded one is excluded, and it is excluded
// as an inadmissible answer rather than as a reason to stop looking.
//
// Admissibility is decided before rank, and the two questions are separate: a
// candidate that cannot name a project is not a rival to one that can, and an
// empty answer is never admitted as a match. What that requires depends on what
// the evidence claims. Row-specific evidence — a parent row — is a claim about
// this lane, so for a lane whose path records a project it must positively
// identify that project. Bucket-wide evidence — a sibling — describes the
// bucket and not the lane, so a sibling that records only an origin still
// answers; that fallback is why deleting a worktree does not lose its label.
// Ranking then decides only among candidates that were already admissible.
func (r *projectNameResolver) worktreePathFallback(wd, bucketDir, parentSessionID string) (string, bool) {
	// A relative record names no checkout: the markers below are matched against
	// the path's SPELLING, so `old-repo/.worktrees/lane` would report `old-repo`
	// as a project from a directory this process has never seen. Absoluteness is
	// tested before the markers rather than only at the basename fallback, since
	// the marker branches return early.
	if !filepath.IsAbs(wd) {
		return "", false
	}
	// The path is resolved before it is classified. A recorded working directory
	// can be a symlink into a checkout, and its lexical parents then describe the
	// symlink rather than the repository: a Git walk from the alias climbs the
	// alias's parents, misses the repository's .git, and the later canonicalization
	// hands the subdirectory a project of its own. Classifying and walking where
	// the path really points is what makes the two agree.
	clean := identifier.ResolveClean(wd)

	// (a) An Evener state-managed lane is classified FIRST, from the state
	// directory that records it, and never falls through to the ancestry-based
	// markers below. Those markers answer from the path's spelling: a state dir
	// that happens to sit inside a repository's own checkout — say under
	// /repo/.worktrees/lane/... — contains an ancestral ".worktrees" segment for
	// every lane in it, so the marker loop would name the enclosing repository
	// before the lane's verified parent could name the lane's own project.
	stateDir, _, ownerSessionID, managedProjectID, isStateWorktree := r.stateWorktreeOwner(clean, bucketDir)

	// (b) In-repo worktrees (/.worktrees/<name>, /.claude/worktrees/<name>, /.git/worktrees/<name>)
	// are considered only for paths that are not recognized state lanes.
	if !isStateWorktree {
		if name, isWorktree := inRepoWorktreeProject(clean); isWorktree {
			return name, true
		}
	}

	// (c) Evener state-dir worktrees. The predicate is the layout itself, not a
	// lookalike: a managed worktree is written at <stateDir>/worktrees/<lane> and
	// a delegate's at <stateDir>/sessions/<sid>/worktrees/<lane>, where stateDir
	// is this bucket or a bucket proven to live under this state root.
	if !isStateWorktree {
		return "", false
	}
	if bucketDir == "" {
		return "", true
	}
	bound := filepath.Clean(bucketDir)

	// Every metadata read below comes from bound: the bucket discovery validated
	// for this row. A recorded path that points into another bucket is still a
	// state worktree — its label must not fall through to the lane leaf — but the
	// other bucket is never read, so neither its metadata nor a symlink it holds
	// can name the project. What remains available is inference inside bound.
	var found []projectEvidence

	// A managed lane records the project it belongs to in its own path, so the
	// bucket's own project ID is its basename — that is where
	// RuntimeDirForProjectWithStateHome writes it, <stateRoot>/projects/<id>.
	// Hashing the bucket's path instead answers with a different ID for the same
	// repository, making a lane in its own bucket read as foreign.
	//
	// A legacy bucket records no project, and that is UNKNOWN rather than
	// conflicting: its sessions still all describe one repository, so origin-only
	// sibling evidence answers there. Calling the unknown ID a conflict marked
	// every managed lane in a legacy bucket foreign and threw that fallback away.
	bucketProjectID, bucketProjectKnown := r.bucketProjectID(bound)
	// foreignProject is a managed lane that belongs to another repository than the
	// one the bucket records, which only --state-dir pointed at the wrong bucket
	// produces. When the bucket records no project there is nothing to conflict
	// with, so the lane is not foreign — it is merely unconfirmed.
	foreignProject := managedProjectID != "" && bucketProjectKnown && managedProjectID != bucketProjectID

	// Admissibility is a question about identity, asked before rank: a candidate
	// that is about a different repository is dropped, and dropping it must leave
	// the others standing. It filters candidates rather than returning from the
	// scan for exactly that reason.
	admissible := func(projectID string) bool {
		switch {
		case managedProjectID == "" || projectID == "":
			return !foreignProject
		case projectID != managedProjectID:
			return false
		default:
			return true
		}
	}
	// namesTheLane is stricter, and only row-specific evidence has to meet it.
	// A parent is a claim about THIS lane, so for a lane whose path records a
	// project the parent must positively identify that same project: an empty
	// project ID is "this source knows nothing", not a match, and admitting it
	// lets a parent from another repository's bucket name the lane. Bucket-wide
	// sibling evidence is a different claim — it describes the bucket, not the
	// lane — so it keeps the origin-only fallback admissible() allows.
	namesTheLane := func(projectID string) bool {
		return managedProjectID == "" || projectID == managedProjectID
	}

	// The strongest evidence there can be, and the one that outlives every
	// checkout: the project ID in a managed lane's own path. It carries no
	// display name of its own, so it is a filter here and a name only when
	// something else agrees with it.
	if managedProjectID != "" {
		found = append(found, projectEvidence{projectID: managedProjectID, rank: evidenceRankRecorded})
	}

	// The worktree's own owner: the session this worktree was made for. Its
	// metadata names the project for this worktree specifically. The answer is
	// deliberately not cached — one state dir holds worktrees from more than one
	// repository, so caching an owner's project would mislabel the next worktree
	// resolved through it.
	//
	// A refused or unreadable owner is no evidence: the owner may be gone with the
	// lane, and that must not stop the parent or a sibling from answering.
	if sameBucket(stateDir, bound) && ownerSessionID != "" {
		if meta, ok := r.loadOwnedSessionMeta(bound, ownerSessionID); ok {
			ownerOrigin := strings.TrimSpace(meta.EnvInfo.GitOriginURL)
			// The saved origin is the strongest thing this owner can say, and it is
			// the only candidate here that needs nothing on disk. It is returned
			// before anything below is touched: reading the owner's record resolves
			// its recorded paths, which is a filesystem call on a directory that may
			// be gone, or on a network mount that has stalled, and returning here also
			// skips the parent metadata read and the bucket-wide sibling scan. A
			// read-only search must not wait on a mount to answer a question its own
			// metadata already answered.
			//
			// Nothing admissible can outrank it. Every other owner-derived candidate
			// ranks below the origin (the restore root and the home directory), and a
			// parent or sibling ranks below the owner outright. The one source stronger
			// than a display name — the project ID in a managed lane's own path — is a
			// filter rather than a name, and never coexists with an owner, because a
			// managed lane records no owner session. So this is rank 0 by another
			// name: it wins, and it carries no entry in the rank table.
			//
			// An inadmissible origin does not license the shortcut, so the record is
			// still read for it: it may hold the only evidence this row accepts. An
			// origin whose last segment is empty names no repository either, and
			// returning it would answer the row with a name that is not one while
			// the record still holds its restore root.
			if ownerOrigin != "" && admissible("") && repoBasename(ownerOrigin) != "" {
				return repoBasename(ownerOrigin), true
			}
			// The owner's record is read as a record, through the same lookup as
			// every other record. Its restore root leads because it is the preferred
			// display source, but a field that establishes nothing does not veto the
			// fields after it: an owner launched with a relative --dir records a
			// restore root that names no checkout while its working directory still
			// names one, and a session launched through a symlink records an alias
			// that dangles once the lane is removed while its saved lane path still
			// records the project.
			//
			// Every path is read through the same lane boundary. When the state home
			// sits inside a checkout, an unbounded walk from a deleted lane finds that
			// checkout's .git and names the transcript after the repository that
			// happens to enclose the state dir, before the parent lookup can recover
			// the project the lane belonged to. A recognized lane therefore answers
			// nothing here — its leaf is a lane name, never a repository — and the
			// parent or a sibling is what still answers.
			checkout, recorded, _, isLane := r.projectRecord(meta, bound)
			switch {
			case checkout != "":
				found = append(found, projectEvidence{name: filepath.Base(checkout), projectID: recorded, rank: evidenceRankOwnerRestore})
			case isLane:
				// A recognized lane contributes nothing, so the parent or a sibling
				// can still answer.
			default:
				// An ordinary recorded directory that no longer resolves: its basename
				// is the recorded-path fallback, and it is not a claim about projects.
				// It has to be absolute for the reason every other recorded path does:
				// a relative one names no checkout, and "." would label the row.
				if display := strings.TrimSpace(meta.HomeDir()); display != "" && filepath.IsAbs(display) {
					found = append(found, projectEvidence{name: filepath.Base(display), rank: evidenceRankOwnerHome})
				}
			}
		}
	}

	// A managed worktree at <stateDir>/worktrees/<projectID>/<lane> records no
	// owner session, and a delegate's lane at
	// <stateDir>/sessions/<sid>/worktrees/<lane> records one whose metadata can be
	// gone with the lane. Both record their parent, and a lane is created as a
	// worktree of its parent's repository, so a parent in the same bucket as the
	// lane names the project.
	//
	// A parent in a DIFFERENT bucket does not: its metadata describes this
	// bucket's repository, and the lane it names belongs to another one. Evidence
	// has to tie the parent to this lane, which only two things do — the parent is
	// the lane's own recorded owner, or the lane's path records the project. A
	// parent whose own checkout is gone still offers its saved origin: the origin
	// names a repository without needing anything on disk.
	if parentSessionID != "" {
		tiedToLane := sameBucket(stateDir, bound) || managedProjectID != "" || parentSessionID == ownerSessionID
		// The whole lookup is gated, not only the shortcut below. Reading the
		// parent's record resolves every path it carries, and when the owner has
		// already answered, that resolution cannot change the result: the owner is
		// the row's own record and outranks a parent at every rank a parent can
		// reach. A parent recorded on an unavailable mount would otherwise hold a
		// search whose answer was settled before the read.
		if tiedToLane && !evidenceWins(found, admissible, evidenceRankParentOrigin) {
			if parent, ok := r.loadOwnedSessionMeta(bound, parentSessionID); ok {
				// LOCAL BEFORE REMOTE, and the parent is row-specific evidence, so it
				// outranks the bucket-wide scan below. A verified parent's saved origin
				// is a string in its metadata and needs nothing on disk. When the lane
				// records no project of its own there is no ID to check that origin
				// against, so it settles the label outright and the parent's recorded
				// paths — a walk that can block on an unavailable mount — are never
				// touched.
				//
				// A managed lane does need the walk: its path records a project, and a
				// parent names the lane only by positively identifying that same
				// project. The origin cannot supply an ID, so that case falls through.
				if managedProjectID == "" && !foreignProject {
					if origin := strings.TrimSpace(parent.EnvInfo.GitOriginURL); origin != "" && repoBasename(origin) != "" {
						return repoBasename(origin), true
					}
				}
				checkout, recorded, resolved, _ := r.recordedProject(parent, bound)
				// A parent whose checkout has moved names nothing on disk, but its
				// recorded absolute path still hashes to the project ID a lane under it
				// would carry. Offer that as the parent's project so the admissibility
				// test judges it like any other evidence: a recording that matches the
				// lane identifies it, and one that names another project is refused.
				if recorded == "" {
					if _, projectID := r.recordedOrdinaryProject(parent, bound); projectID != "" {
						recorded = projectID
					}
				}
				// A managed lane records its project in its path, so a parent must
				// positively identify that same project before it can name the
				// lane. A session-owned lane records no project, so there the
				// owner relation ties the parent and its evidence answers as it is.
				if namesTheLane(recorded) && admissible(recorded) {
					if origin := strings.TrimSpace(parent.EnvInfo.GitOriginURL); origin != "" {
						found = append(found, projectEvidence{name: repoBasename(origin), projectID: recorded, rank: evidenceRankParentOrigin})
					}
					if resolved && checkout != "" {
						found = append(found, projectEvidence{name: filepath.Base(checkout), projectID: recorded, rank: evidenceRankParentCheckout})
					}
					// The parent's checkout may have moved with the record still naming
					// where it was. The recording is evidence even then: an absolute path
					// hashes to the project ID a lane under it would carry, so offering
					// that ID lets the row's own admissibility decide whether this parent
					// names the lane. Without it a pruned lane in a flat --state-dir
					// loses the label its parent's recording still supplies, because the
					// recorded-path fallback lived only in the sibling scan.
					if !resolved || checkout == "" {
						if gone, projectID := r.recordedOrdinaryProject(parent, bound); projectID != "" {
							found = append(found, projectEvidence{name: filepath.Base(gone), projectID: projectID, rank: evidenceRankParentCheckout})
						}
					}
				}
			}
		}
	}

	// Sibling inference answers only for a worktree recorded inside this same
	// bucket: a row discovered in bucket A can record a worktree that lives in
	// bucket B, and A's sessions describe A's repository. Where the bucket may be
	// used at all is classifyBucket's answer, not a second test here.
	//
	// The scan is skipped outright once admissible row-specific evidence already
	// holds the strongest rank available to it. The scan is bucket-wide, so its
	// cost is one checkout resolution per sibling; paying that for a row an owner
	// or a verified parent has already answered is what turned a 1,000-sibling
	// bucket into 1,000 walks per result.
	siblingsAllowed := sameBucket(stateDir, bound) && r.classifyBucket(bound) != bucketUnrelated
	if siblingsAllowed && evidenceWins(found, admissible, evidenceRankSiblingOrigin) {
		siblingsAllowed = false
	}
	if siblingsAllowed {
		// A managed lane verifies a candidate's project ID, so its sibling snapshot
		// has to carry IDs. Every other row is asking for a name, and reading
		// origins alone answers it.
		//
		// A candidate that states NO project is unverified: nothing in it names a
		// repository, so the only thing that can tie it to this row's project is
		// the bucket's own verified scope. A project bucket has one — its name is
		// the project ID — and a flat or shared bucket does not. Admitting an
		// unverified label in a bucket without verified scope is how a pruned lane
		// came to take a different repository's saved origin.
		//
		// The scope is what licenses the candidate, so the SAME test applies to a
		// row that records no project of its own: having none only means it cannot
		// refuse the candidate, not that it may inherit anything the bucket ever
		// saw. A shared override pools sessions from several repositories, and its
		// last writer's origin is no claim about an ownerless lane there. A legacy
		// bucket keeps the fallback for exactly those rows, because its sessions
		// describe one repository even though its name does not record which; a
		// managed lane there still compares project IDs, and an unverified
		// candidate gives it nothing to compare.
		kind := r.classifyBucket(bound)
		verifiedScope := kind == bucketProject
		legacyNameOnly := kind == bucketLegacy && managedProjectID == ""
		for _, cand := range r.siblingEvidenceFor(bound, managedProjectID != "") {
			// The row's own eligibility, applied to evidence the bucket produced
			// once. This is why the evidence is not a cached label: the same
			// sibling is admissible for one row and not for another.
			if cand.projectID == "" && !verifiedScope && !legacyNameOnly {
				continue
			}
			if admissible(cand.projectID) {
				found = append(found, cand)
			}
		}
	}

	// Rank the candidates and take the strongest. A candidate whose project
	// contradicts the lane's recorded project never reaches here: it is the same
	// repository test applied to every source, so a refused interpretation of one
	// source leaves the others untouched.
	//
	// A verified identifier outranks an inference, and that outranking crosses
	// ranks rather than only breaking ties. A candidate whose project ID is empty is
	// unknown-project evidence: admissible, and the fallback that keeps a pruned
	// lane's label alive, but not a claim about THIS lane. One that positively names
	// the lane's recorded project IS that claim. Comparing them by rank alone lets
	// the empty one win — an origin recorded in a bucket that later served another
	// repository outranks a sibling that resolves to the lane's own checkout — and
	// the answer then depends on which sibling happened to be read first.
	//
	// So a positive match is tried first and rank decides only among the candidates
	// of the same standing. The unverified candidates remain the answer whenever no
	// positive match exists, which is what keeps origin-only inference working.
	best := projectEvidence{rank: evidenceRankBasename + 1}
	bestMatches := false
	for _, cand := range found {
		if cand.name == "" || !admissible(cand.projectID) {
			continue
		}
		matches := managedProjectID != "" && cand.projectID == managedProjectID
		switch {
		case matches && !bestMatches:
			best = cand
			bestMatches = true
		case matches == bestMatches && cand.rank < best.rank:
			best = cand
		}
	}
	if best.name == "" {
		return "", true
	}
	return best.name, true
}
