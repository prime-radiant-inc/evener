package transcriptsearch

import (
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// projectName is the display project string: basename of EnvInfo.GitOriginURL
// when present, else derived from the main repository root (for git worktrees or
// checkouts) or bucket metadata, falling back to WorkingDir basename.
// A trailing ".git" is stripped so "…/evener.git" displays as "evener".
func projectName(m schema.SessionMeta, bucketDir ...string) string {
	bDir := ""
	if len(bucketDir) > 0 {
		bDir = bucketDir[0]
	}
	return newProjectNameResolver().projectName(m, bDir)
}

// isDirectory reports whether path names an existing directory, following
// symlinks.
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// mainRootResult is one directory's complete structural answer. The refusal is
// stored as its own field, not folded into an empty root, because "no repository
// here" and "a repository here that could not be read" are different answers and
// only the first licenses treating the directory as a project of its own.
type mainRootResult struct {
	root    string
	refused bool
}

type projectNameResolver struct {
	stateRootCache []string
	// bucketMetas is the session metadata candidate discovery already read for
	// each bucket. The sibling scan needs every row in the bucket, and discovery
	// has just read all of them; rereading them once per labelled row decodes the
	// same directory once per result. It is discovery's snapshot, not a cache this
	// resolver maintains, so a bucket that did not take part in the search is
	// still read when it is needed.
	bucketMetas map[string][]schema.SessionMeta
	// siblingEvidence caches each bucket's SIBLING evidence — the candidate
	// answers its sessions produce — for the life of one search. It is not a
	// label cache: eligibility is a property of the row asking, and is applied to
	// this evidence per row rather than baked into it. What it saves is the
	// filesystem work of resolving every sibling's recorded checkout once per
	// bucket instead of once per result row.
	siblingEvidence map[siblingEvidenceKey][]projectEvidence
	// pathResolutions counts the recorded paths this resolver turned into project
	// evidence. It is diagnostic, not bookkeeping: two orders of the same evidence
	// produce the same LABEL, and only the work differs. A test that has to prove a
	// lookup avoided a filesystem walk — the walk an unavailable mount stalls —
	// asserts on this rather than on the answer, which cannot tell the two orders
	// apart.
	pathResolutions int
	// mainRoots is each directory's complete structural answer, for the life of
	// one search. A search labels its rows in one loop, so a plain map is enough.
	mainRoots map[string]mainRootResult
	// mainRootLookups counts the structural walks this resolver ran. It is
	// diagnostic, not bookkeeping: a repeated walk rewrites the same mainRoots
	// key, so the map's length cannot tell a reused answer from a repeated walk,
	// and the LABEL cannot tell them apart either. A test that has to prove the
	// walk was reused asserts on this.
	mainRootLookups int
}

// siblingEvidenceKey names one bucket's sibling snapshot. needProjectID is part
// of the identity because it decides what the snapshot contains: the form that
// resolves each sibling's recorded path carries project IDs, and the form that
// does not carries labels only. They are not interchangeable.
type siblingEvidenceKey struct {
	bucketDir     string
	needProjectID bool
}

// bucketKind classifies the state directory a row was discovered in. Membership
// in the state tree is proven by the configured state root, never by a path's
// spelling, and the four outcomes are the only four the rest of the resolver
// needs to distinguish.
type bucketKind int

const (
	// bucketUnrelated is not under the configured state root at all: a flat
	// --state-dir, an unrelated shared override, or an ordinary directory. Its
	// sessions can be from any repository, so bucket-wide inference is never
	// sound here.
	bucketUnrelated bucketKind = iota
	// bucketLegacy is under the configured state root but does not encode a
	// project ID in its name, which older state dirs still look like. It is a
	// recognized project bucket — one repository per bucket — so origin-only
	// sibling evidence still answers. The project ID itself is unknown, and
	// unknown is not a conflict.
	bucketLegacy
	// bucketShared is the shared-override name under the configured state root: a
	// directory where sessions from several repositories are deliberately pooled,
	// which is what pointing --state-dir at one is for. It is part of the state
	// tree, so it stays searchable and every row-specific record in it still
	// answers, but nothing about it says its sessions served ONE repository, so
	// an unverified candidate there may not speak for a row.
	bucketShared
	// bucketProject is under the configured state root with its project ID in its
	// basename, which is where RuntimeDirForProjectWithStateHome writes it.
	bucketProject
)

// sharedBucketName is the basename the state tree reserves for a shared
// override: <stateHome>/evener/projects/shared. It is a name, not a layout: the
// directory sits exactly where a project bucket does, and only the name says
// that its sessions were pooled from more than one repository.
const sharedBucketName = "shared"

// projectEvidence is one candidate answer for a row's project label, with the
// strength of the evidence that produced it. The resolver collects every
// candidate it can reach and returns the strongest. A candidate that is refused
// or unreadable contributes nothing at all — it is no evidence about this row's
// project, never evidence against it, so it must not veto the others.
//
// projectID is the project the source itself names, or "" when the source
// carries no project identity (a saved Git origin does not). It is what decides
// whether the candidate is admissible for a lane whose own path records a
// project.
type projectEvidence struct {
	name      string
	projectID string
	rank      int
}

// The evidence ranking, strongest first. Lower ranks win.
const (
	// The project ID recorded in a managed lane's own path. It outlives the
	// checkout, so it is the strongest record of which project a lane served —
	// as the filter that admits or refuses the other candidates.
	evidenceRankRecorded = 10
	// The worktree owner's own metadata: the session this worktree was made for.
	// Its saved origin is authoritative and is returned before ranking, so it has
	// no rank here; its restore root is next and a bare home directory the weakest
	// thing it can say.
	evidenceRankOwnerRestore   = 21
	evidenceRankOwnerHome      = 22
	evidenceRankParentOrigin   = 30
	evidenceRankParentCheckout = 31
	// A sibling's saved origin outranks its recorded restore root, which
	// outranks a main checkout resolved from its Git pointer. That is the order
	// the two-pass scan established: an explicit record of the repository beats a
	// directory that merely happens to resolve to one.
	evidenceRankSiblingOrigin   = 40
	evidenceRankSiblingRestore  = 41
	evidenceRankSiblingCheckout = 42
	// The path's own basename, which says nothing about projects at all.
	evidenceRankBasename = 50
)

// newProjectNameResolver builds a resolver for one search. bucketMetas is the
// metadata candidate discovery already read, when the caller has it: the sibling
// scan needs every row in a bucket, and passing it in keeps the search from
// decoding the same bucket once per labelled row.
func newProjectNameResolver(bucketMetas ...map[string][]schema.SessionMeta) *projectNameResolver {
	// The sibling-evidence map is allocated HERE, with the resolver, rather than
	// lazily on the success path. It has two write sites — the symlink refusal and
	// the completed scan — and a lazy allocation before only one of them left the
	// other writing to a nil map, which panics rather than merely mislabelling.
	// Allocating once at construction removes the ordering dependency instead of
	// adding a second early return that a later edit can miss.
	r := &projectNameResolver{
		siblingEvidence: make(map[siblingEvidenceKey][]projectEvidence),
		mainRoots:       make(map[string]mainRootResult),
	}
	if len(bucketMetas) > 0 {
		r.bucketMetas = bucketMetas[0]
	}
	return r
}

// Project-label precedence.
//
// The label is chosen from several sources, and the order among them is one
// rule, applied at every site that reads evidence. Stated once, here, because
// each site below is an instance of it rather than a rule of its own:
//
//  1. What the ROW itself states: its own saved origin, then its own record's
//     project ID (a managed lane's path), then a live checkout it names.
//  2. What a record the row is TIED TO states: its owner, then its verified
//     parent. Row-specific evidence must name the lane's project when the lane
//     records one.
//  3. Bucket-wide inference from siblings. It describes the bucket, not the
//     lane, so it only answers once nothing row-specific did.
//  4. The path's own basename.
//
// Two properties hold at every site:
//
// LOCAL EVIDENCE OUTRANKS A REMOTE READ. A saved origin is a string in the
// metadata; resolving a recorded path is a filesystem call that can block on an
// unavailable mount. A site that needs only a name reads the string first and
// walks only if that fails. A site that needs a project ID has to walk, because
// the ID is what the walk produces.
//
// VERIFIED EVIDENCE OUTRANKS UNVERIFIED. A candidate that states a project ID
// can be checked against the lane's; one that states none cannot, and so may
// only answer where the bucket has independently verified per-project scope and
// the row has no project of its own to contradict. A row-specific source that
// can be verified always beats a bucket-wide source that cannot.
func (r *projectNameResolver) projectName(m schema.SessionMeta, bucketDir string) string {
	// An origin whose last segment is empty once ".git" is stripped names no
	// repository, so it is no evidence. Returning it would answer the row with an
	// empty name and skip every field after it that still can.
	if origin := strings.TrimSpace(m.EnvInfo.GitOriginURL); origin != "" {
		if name := repoBasename(origin); name != "" {
			return name
		}
	}
	wd := strings.TrimSpace(m.HomeDir())
	if wd == "" {
		wd = strings.TrimSpace(m.EnvInfo.WorkingDir)
	}
	if wd == "" {
		return ""
	}

	// 1. A state-managed lane is identified first, from the state directory that
	// records it. A lane whose checkout is gone has no .git to stop a Git walk,
	// so the walk would climb past the lane root and answer with whichever
	// repository encloses the state dir — a guess about a lane whose identity the
	// state directory recorded. The walk is therefore confined to the lane root,
	// where a live lane's own pointer still resolves.
	//
	// The alias is resolved BEFORE that decision, because it is what chooses the
	// boundary. A recorded working directory can be a symlink to a lane whose own
	// directory survives; classified by the alias, the path is not a lane at all,
	// so the walk would be unbounded, would climb out of the lane, and would name
	// the repository enclosing the state directory before the verified parent was
	// consulted. The same resolved form is what the bounded walk and the metadata
	// fallback below both see.
	//
	// Every recorded path is tried for that classification, not just the display
	// one. A session launched through a symlink to its lane records the symlink as
	// its working directory and the lane itself as its worktree path; once the lane
	// is removed the alias dangles, and reading only the alias would walk Git from
	// a name that resolves nowhere and label the transcript with whatever encloses
	// it. The lane that the record names is the identity, so it is found wherever
	// the record kept it.
	//
	// A lane that answers nothing is REMEMBERED, not returned from. The record
	// carries the root the session entered from as well, and a pruned lane whose
	// checkout survives names the project through that root. Answering "" for the
	// lane would discard a field that still says which project the session
	// belonged to, which is the same mistake as letting a field that establishes
	// nothing veto the ones after it.
	//
	// A recorded path that is not absolute names no checkout at all: it would be
	// walked relative to this process's directory, which is not where the session
	// ran. Records are written absolute; one that is not is no evidence here.
	laneSeen := false
	lanePath := ""
	laneProjectID := ""
	for _, recorded := range recordPaths(m) {
		if !filepath.IsAbs(recorded) {
			continue
		}
		recorded = identifier.ResolveClean(recorded)
		if _, laneRoot, _, managedProjectID, isLane := r.stateWorktreeOwner(recorded, bucketDir); isLane {
			if root := resolveMainRootWithin(recorded, laneRoot); root != "" {
				return filepath.Base(root)
			}
			if !laneSeen {
				laneSeen = true
				laneProjectID = managedProjectID
				// The path is REMEMBERED, not resolved. Its fallback is bucket-wide
				// inference — an origin an owner, a parent or a sibling saved — and
				// resolving those candidates walks recorded paths. The row still has
				// fields after this one, and its own record may still name the
				// project; asking the fallback here would do that work before either
				// question was put, and the work is what an unavailable mount stalls.
				lanePath = recorded
			}
			continue
		}
		// An ordinary recorded path answers only while the directory it names is
		// still there. Its Git ancestry describes the space the directory occupied,
		// and once it is gone that space belongs to whatever encloses it — an
		// affiliation the directory never had. projectAt is where that rule lives,
		// so this asks it rather than testing existence again here.
		if checkout, _, ok, _, hasGitRoot := r.projectAt(recorded, bucketDir); ok && checkout != "" {
			// A surviving directory that resolves to no Git root is its own project,
			// and its basename is that project's name — unless the path spells an
			// in-repository worktree. The Git metadata that named the repository is
			// what a worktree directory leans on, and when the worktree's own pointer
			// AND the enclosing repository's .git are both gone, the directory still
			// sits where the worktree was. Its leaf is a lane name, so the marker
			// fallback answers instead, exactly as it does for the same path when the
			// record reaches step 3.
			//
			// Only the LABEL changes here. The canonical directory stays the project
			// identity for sibling eligibility, because a hash of the surviving
			// directory is what a lane under it records, and the display name is not
			// part of that comparison.
			if !hasGitRoot {
				if name, isWorktree := inRepoWorktreeProject(checkout); isWorktree {
					return name
				}
			}
			return filepath.Base(checkout)
		}
	}
	if laneSeen {
		// The lane answered nothing on disk, but the record also carries the root
		// the session entered from. When that root is an ordinary directory whose
		// recorded absolute path hashes to the same project ID the lane's own path
		// carries, the recording identifies the lane's project and its basename is
		// the label. This is the same claim the sibling and parent scans accept, so
		// refusing it only here loses a label the rest of the resolver keeps.
		//
		// It is asked BEFORE the lane fallback because the two are not the same kind
		// of claim. A matching restore root is the row's own record positively
		// identifying the project its lane path names. The fallback is bucket-wide
		// inference — an origin another session in the bucket saved — and a bucket
		// that has served more than one repository still holds that origin after the
		// sibling that saved it is gone. Letting the unverified inference answer first
		// is what replaced a label backed by the row's own record with an unrelated
		// sibling's. The fallback still answers when no matching evidence supplies a
		// name, which is what keeps a lane whose only evidence is a sibling labelled.
		//
		// The lane's own leaf stays out of the result: it is a lane name, and only
		// an ordinary restore root names a repository. A lane with no recorded
		// project has nothing to match against, so it keeps the empty answer.
		if laneProjectID != "" {
			if gone, projectID := r.recordedOrdinaryProject(m, bucketDir); projectID != "" && projectID == laneProjectID {
				return filepath.Base(gone)
			}
		}
		// Only now, with every field of the row's own record asked and none of
		// them answering, does bucket-wide inference run. It is the weakest
		// evidence the resolver has, so it answers last rather than first.
		laneFallback, _ := r.worktreePathFallback(lanePath, bucketDir, m.ParentSessionID)
		return laneFallback
	}

	// 2. Resolve the main checkout from the .git layout. A label never needs a
	// process: see mainRootOutcomeClean. Gated on the directory existing for the
	// reason step 1 gives: a walk from a path that is gone describes its
	// surroundings, not the checkout that used to sit there.
	//
	// It is gated on being absolute for the reason step 1 gives, and that reason
	// applies to wd even though step 1 skipped it: a relative record names no
	// checkout of its own. Walking "." resolves against THIS process, so a legacy
	// row that saved --dir . would take the label of whichever repository the
	// search happens to be running in.
	if filepath.IsAbs(wd) && isDirectory(wd) {
		if root := r.resolveMainRoot(wd); root != "" {
			return filepath.Base(root)
		}
	}

	// A lane under the session's own absolute worktree_dir carries its project ID
	// as one under the state directory does, so the same evidence names it. This
	// comes before the markers, which would answer with whatever checkout
	// encloses that directory.
	if setting := m.Config.WorktreeDir; bucketDir != "" && filepath.IsAbs(setting) {
		if rel, err := filepath.Rel(worktree.CanonicalOrClean(setting), worktree.CanonicalOrClean(wd)); err == nil {
			projectID, lane, _ := strings.Cut(rel, string(filepath.Separator))
			if lane != "" && identifier.ValidateProjectID(projectID) == nil {
				name, _ := r.worktreePathFallback(filepath.Join(bucketDir, "worktrees", projectID, lane), bucketDir, m.ParentSessionID)
				return name
			}
		}
	}

	// 3. ONLY if wd is structurally a worktree path whose checkout directory has no .git layout to resolve:
	if name, isWorktree := r.worktreePathFallback(wd, bucketDir, m.ParentSessionID); isWorktree {
		return name
	}

	// A lane under the session's own relative worktree_dir, which no built-in
	// marker spells.
	if setting := m.Config.WorktreeDir; filepath.IsAbs(wd) && filepath.IsLocal(setting) {
		sep := string(filepath.Separator)
		if name, isWorktree := inRepoWorktreeProject(identifier.ResolveClean(wd), sep+filepath.Clean(setting)+sep); isWorktree {
			return name
		}
	}

	// 4. For any ordinary directory (e.g. /home/jesse/my-notes), return
	// filepath.Base(wd). A record that is not absolute names no checkout, which is
	// the rule steps 1 and 3 already apply to every recorded path; answering "."
	// here would label the row with a directory name that is not a name at all,
	// and one that every relative record shares.
	if !filepath.IsAbs(wd) {
		return ""
	}
	return filepath.Base(wd)
}
