package transcriptsearch

import (
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// bucketMetaSnapshot returns the session metadata for a bucket: discovery's own
// snapshot when the search supplied it, and a fresh read otherwise. A search
// labels many rows from one bucket and the sibling scan needs every row's
// metadata, so rereading it per labelled row decodes the same directory once per
// result — the cost the review measured at one full decode per row.
//
// The read is never cached here. A bucket discovery did not enumerate is read
// when a row actually needs it, and a failure is not remembered, so a transient
// error cannot become a label.
func (r *projectNameResolver) bucketMetaSnapshot(bucketDir string) ([]schema.SessionMeta, error) {
	if metas, ok := r.bucketMetas[bucketDir]; ok {
		return metas, nil
	}
	return schema.ListSessionMetas(bucketDir)
}

// classifyBucket is the one place that decides what kind of state directory a
// row was discovered in, and whether bucket-wide sibling evidence may be used
// there at all. Every other site asks this rather than re-deriving eligibility
// from a path or a basename, which is how the same path came to be classified
// one way for the owner lookup and another way for the sibling scan.
//
// The test is the state root's own identification (userdirs.StateHomeForBucketDir plus
// isConfiguredStateHome), never a spelling: a directory that merely looks like
// <root>/projects/<id> is not part of the state tree unless the root says so. A
// flat --state-dir therefore lands in bucketUnrelated, and so does a shared
// override that spells the layout.
//
// Inside the tree, the basename decides between the three recognized kinds. The
// shared override's name is one of them, because it is the one name that says
// its directory was pointed at several repositories on purpose; every other
// non-project name is a legacy bucket, which by convention held one.
func (r *projectNameResolver) classifyBucket(bucketDir string) bucketKind {
	home := userdirs.StateHomeForBucketDir(bucketDir)
	if home == "" || !r.isConfiguredStateHome(home) {
		return bucketUnrelated
	}
	if filepath.Base(bucketDir) == sharedBucketName {
		return bucketShared
	}
	if identifier.ValidateProjectID(filepath.Base(bucketDir)) != nil {
		return bucketLegacy
	}
	return bucketProject
}

// bucketProjectID is the project a bucket records about itself, and whether it
// records one at all. A legacy bucket has none: its name is not a project ID, so
// its project is UNKNOWN, which is a different answer from "its project is
// something else". Treating unknown as a conflicting ID made every managed lane
// stored in a legacy bucket read as foreign and lose the origin-only sibling
// fallback that the bucket genuinely supports.
func (r *projectNameResolver) bucketProjectID(bucketDir string) (id string, known bool) {
	if r.classifyBucket(bucketDir) != bucketProject {
		return "", false
	}
	return filepath.Base(bucketDir), true
}

// evidenceWins reports whether an admissible candidate already holds an answer
// stronger than everything a more expensive source could contribute. When one
// does, reading that source cannot change the result, and its cost — one
// filesystem resolution per candidate it would examine — buys nothing.
//
// floor is the best rank the expensive source could reach, so the question is
// "does something admissible already beat it". It is phrased as a rank
// comparison rather than a list of sources, because the sources are many and the
// ordering between them is one rule: the sibling scan passes the rank its own
// evidence starts at, and the parent branch passes the rank a parent's evidence
// starts at.
func evidenceWins(found []projectEvidence, admissible func(string) bool, floor int) bool {
	for _, cand := range found {
		if cand.name == "" || !admissible(cand.projectID) {
			continue
		}
		if cand.rank < floor {
			return true
		}
	}
	return false
}

// siblingEvidenceFor returns the candidate answers a bucket's sessions produce,
// resolving each sibling's recorded checkout exactly once per search. Eligibility
// is deliberately NOT baked in: the same sibling is admissible for a
// session-owned row and inadmissible for a managed lane of another project, so
// each row applies its own rules to this evidence instead of reading a label
// that was decided for a different row.
//
// needProjectID says the asking row compares project IDs, so each sibling's
// recorded path has to be resolved to supply one. A row that only needs a name —
// a session-owned lane with no project of its own to check against — passes
// false, and then an origin-carrying sibling contributes its label without any
// checkout being resolved at all. That is what keeps a historical checkout on a
// stalled mount from stalling a search whose answer the metadata already held.
//
// A bucket whose sessions/ dir is a symlink is rejected here, once, with
// discovery's own guard rather than a second one written here.
func (r *projectNameResolver) siblingEvidenceFor(bucketDir string, needProjectID bool) []projectEvidence {
	// Reuse is sound only where the underlying metadata is already frozen for this
	// search: discovery read the bucket and handed its snapshot in. Without a
	// snapshot the resolver is reading a live directory, and a cached answer would
	// outlive the write that should have changed it — so that case reads fresh
	// every time and keeps no memory of what it saw.
	_, snapshot := r.bucketMetas[bucketDir]
	// The key carries needProjectID because it decides what this snapshot
	// CONTAINS, not merely who may read it: the ID-bearing form resolves paths the
	// name-only form never touches. Serving one under the other would either drop
	// a project ID a managed lane needs to verify, or walk checkouts for a row that
	// asked for nothing but a name.
	key := siblingEvidenceKey{bucketDir: bucketDir, needProjectID: needProjectID}
	if snapshot {
		if cached, ok := r.siblingEvidence[key]; ok {
			return cached
		}
	}
	if filecheck.SymlinkErrorDeep(schema.SessionsDir(bucketDir), bucketDir) != nil {
		if snapshot {
			r.siblingEvidence[key] = nil
		}
		return nil
	}
	metas, err := r.bucketMetaSnapshot(bucketDir)
	if err != nil {
		// A failed read is not remembered: a transient error must not become a
		// permanent "this bucket has no siblings".
		return nil
	}
	var evidence []projectEvidence
	// A name-only lookup is answered by the first usable origin in the bucket's
	// metadata, and asking for that first is what keeps an originless sibling's
	// checkout from being resolved before it. Resolving a recorded path is the
	// only filesystem work in this scan, and on an unavailable network mount that
	// work blocks the whole read-only search even though the metadata already
	// held the answer. The origin is a saved string, so this pass touches
	// nothing.
	//
	// Only the name-only form takes this shortcut. A caller that compares project
	// IDs needs each sibling resolved to supply one, so there it is the ID that
	// answers and the walk is the point.
	if !needProjectID {
		for _, sm := range metas {
			origin := strings.TrimSpace(sm.EnvInfo.GitOriginURL)
			if origin == "" {
				continue
			}
			name := repoBasename(origin)
			// An origin whose last segment is empty once ".git" is stripped — a
			// local mirror spelled as a path ending in "/.git" — names no
			// repository, so it is no evidence. Answering it would stop the pass
			// with an empty name before a sibling that can answer is read.
			if name == "" {
				continue
			}
			evidence = []projectEvidence{{name: name, rank: evidenceRankSiblingOrigin}}
			if snapshot {
				r.siblingEvidence[key] = evidence
			}
			return evidence
		}
	}
	for _, sm := range metas {
		// A saved origin is authoritative and needs nothing on disk, so it is read
		// BEFORE the checkout is resolved. The other order is what made a single
		// historical checkout on a stalled mount stall the whole search even though
		// the bucket's own metadata already answered: recordedProject resolves every
		// recorded path, and an origin-carrying sibling does not need that resolution
		// to contribute a name.
		//
		// The project ID is the one thing an origin cannot supply on its own — an
		// origin is a URL, not a path — so it is resolved only for the rows that
		// compare IDs. That is a property of the ASKING ROW, not of the bucket, which
		// is why it is part of this snapshot's cache key.
		//
		// An origin whose last segment is empty once ".git" is stripped names no
		// repository, so it is no evidence. It must not be treated as one either
		// way: not appended as an empty answer, and not allowed to skip the rest of
		// the record, because the sibling's recorded restore root and checkout can
		// still name its project.
		if origin := strings.TrimSpace(sm.EnvInfo.GitOriginURL); origin != "" && repoBasename(origin) != "" {
			recorded := ""
			if needProjectID {
				_, recorded, _, _ = r.recordedProject(sm, bucketDir)
			}
			evidence = append(evidence, projectEvidence{name: repoBasename(origin), projectID: recorded, rank: evidenceRankSiblingOrigin})
			continue
		}
		checkout, recorded, _, isLane := r.recordedProject(sm, bucketDir)
		// An explicit restore root is the next best record, and it answers even when
		// the directory it names has moved: the recording is the evidence, not the
		// checkout. Both are ranked above a checkout that merely resolves.
		if restore := strings.TrimSpace(sm.WorktreeRestoreRoot); restore != "" {
			// A restore root that still resolves answers with the checkout it
			// resolves to — a restore root in a repository subdirectory names the
			// repository, not the subdirectory. When it does not resolve the
			// recording is the evidence: an ordinary recorded directory keeps its
			// basename even after it moves, while a recognized state lane's leaf is
			// a lane name and answers nothing.
			switch {
			case checkout != "":
				evidence = append(evidence, projectEvidence{name: filepath.Base(checkout), projectID: recorded, rank: evidenceRankSiblingRestore})
			case isLane:
				// The lane's own leaf is a lane name, so it never labels anything. The
				// restore root is a SEPARATE field, though, and it can still name the
				// repository: a sibling cut from a checkout and then moved into a lane
				// carries both the pruned lane path — which is where its project ID comes
				// from — and the absolute root it was cut from. When that root's canonical
				// path hashes to the very ID the lane path records, the two fields agree,
				// and their agreement is the claim this candidate makes. Discarding it
				// only because the lane path was read first drops a label another
				// originless lane in the bucket depends on.
				//
				// It stays a candidate with an ID rather than a bare name, so a row of a
				// different project still refuses it: the ID is matched at the same
				// admissibility test as every other ID-bearing candidate.
				if recorded != "" && filepath.IsAbs(restore) {
					canonicalRoot := worktree.CanonicalOrClean(restore)
					if identifier.ProjectFromCanonicalPath(canonicalRoot).ID == recorded {
						evidence = append(evidence, projectEvidence{name: filepath.Base(canonicalRoot), projectID: recorded, rank: evidenceRankSiblingRestore})
					}
				}
			default:
				// A relative restore root names no directory: it would be read against
				// this process's directory, and "." is a label every such record
				// shares. The structural lookup already refuses it; the basename
				// fallback must not reintroduce it.
				if filepath.IsAbs(restore) {
					evidence = append(evidence, projectEvidence{name: filepath.Base(restore), projectID: recorded, rank: evidenceRankSiblingRestore})
				}
			}
			continue
		}
		// Otherwise the sibling's own checkout names the repository. A state lane
		// whose checkout is gone names no directory to read a label from, so it
		// supplies nothing rather than its lane name.
		if checkout != "" {
			evidence = append(evidence, projectEvidence{name: filepath.Base(checkout), projectID: recorded, rank: evidenceRankSiblingCheckout})
		} else if !isLane {
			// The checkout is gone and the record names an ordinary directory, so
			// nothing on disk can say what it was. The recording still can: hashing
			// its absolute path yields the project ID a managed lane would have been
			// created under. Offering that ID rather than a bare name is what keeps
			// this the same predicate as every other candidate — the ROW decides
			// whether the ID is its project, so a sibling from another repository is
			// still refused, and a lane name never reaches here at all.
			if gone, projectID := r.recordedOrdinaryProject(sm, bucketDir); projectID != "" {
				evidence = append(evidence, projectEvidence{name: filepath.Base(gone), projectID: projectID, rank: evidenceRankSiblingCheckout})
			}
		}
	}
	if snapshot {
		r.siblingEvidence[key] = evidence
	}
	return evidence
}
