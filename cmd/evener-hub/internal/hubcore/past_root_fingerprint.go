package hubcore

import (
	"cmp"
	"encoding/binary"
	"hash"
	"hash/fnv"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// shownMetaFields are the SessionMeta fields a navigation row can show, as
// dotted paths into struct-valued fields. rootFingerprint hashes exactly these,
// so a write that changes one refreshes the row and a write that changes only
// something else does not.
//
// Where each is read: ID, Name and ForkLabel build the title
// (nodeTitle); ParentSessionID, IsSubagent and ForkLabel place the row
// (nestedSessionIDs, nodeKind); WorkspaceRef is the ref the row carries and the
// session it stands for (conversationSessions); WorktreePath, WorktreeManaged,
// WorktreeRestoreRoot and EnvInfo.WorkingDir resolve the project
// (EffectiveWorkingDir); EnvInfo.GitBranch is the branch; EnvInfo.GitOriginURL
// identifies the repository projects coalesce by; Origin classifies test
// runs; CreatedAt and UpdatedAt order and age the row; TurnCount and
// AcceptedInputTurns decide dormancy; Model, LastMessage and LastTurnEndedAt are
// row facts for an ended session; ObservedBy re-saves without moving UpdatedAt;
// Manager and ProjectManager mark the role and scope; JobTreeRootSessionID feeds the
// restart-required ownership walk; MCPToolsEnabled lets an archived navigation
// row advertise the session's MCP surface tools.
var shownMetaFields = []string{
	"ID", "Name", "ForkLabel", "ParentSessionID", "IsSubagent", "WorkspaceRef",
	"Origin", "Model", "Manager", "ProjectManager", "MCPToolsEnabled", "CreatedAt", "UpdatedAt", "LastTurnEndedAt", "LastMessage",
	"TurnCount", "AcceptedInputTurns", "ObservedBy",
	"WorktreePath", "WorktreeManaged", "WorktreeRestoreRoot",
	"EnvInfo.WorkingDir", "EnvInfo.GitBranch", "EnvInfo.GitOriginURL", "JobTreeRootSessionID",
}

// notShownMetaFields are the SessionMeta fields no navigation row reads. A
// SessionMeta field on neither list fails TestShownMetaFieldsCoverSessionMeta,
// which is what forces the next added field to be classified.
var notShownMetaFields = []string{
	"OriginalPrompt", "ProfileID", "ACPHarness", "MCPMode", "MCPChildrenEnabled", "CheapModel", "VisionModel", "Config", "Revision",
	"TurnBudgetWarningEmitted", "LastInputTokens", "LastInputMeasuredLen", "LastInputAnchor", "LastInputTarget",
	"ContextWindow", "ContextWindowSource", "NameSource", "NameUpdatedAt",
	"DivergenceTurn", "Goal", "PinnedNote", "Skills", "MemorySaveUnavailable", "HumanNote", "AgentNote",
	"DisplayHTMLAvailable",
	"SessionURLs", "EnvContext", "CumulativeUsage",
	"WorkMillis", "JobTreeRevision", "ScratchTempDir", "ScratchTreeRootID",
	"ScratchDirSessionID", "LaunchEnvBaseline",
	"LaunchSystemPrompt",
	"EnvInfo.Platform", "EnvInfo.OSVersion", "EnvInfo.Today", "EnvInfo.KnowledgeCutoff",
	"EnvInfo.IsGitRepo", "EnvInfo.GitModifiedFiles",
	"EnvInfo.GitUntrackedFiles", "EnvInfo.GitStatusUnknown", "EnvInfo.GitRecentCommitTitles",
	"EnvInfo.GitSnapshotFailed",
	// The hub's own saved metas record only the raw origin; GitRepository rides
	// a remote row's in-memory meta and never reaches a past row.
	"EnvInfo.GitRepository",
	"EnvInfo.Workspace",
	"EnvInfo.Resources",
}

// metaFieldIndex resolves a dotted SessionMeta field path to a reflect index.
func metaFieldIndex(path string) ([]int, bool) {
	var index []int
	typ := reflect.TypeFor[schema.SessionMeta]()
	for name := range strings.SplitSeq(path, ".") {
		if typ.Kind() != reflect.Struct {
			return nil, false
		}
		field, ok := typ.FieldByName(name)
		if !ok {
			return nil, false
		}
		index = append(index, field.Index...)
		typ = field.Type
	}
	return index, true
}

// shownMetaFieldIndexes are shownMetaFields resolved to reflect index paths once.
var shownMetaFieldIndexes = func() [][]int {
	indexes := make([][]int, len(shownMetaFields))
	for n, path := range shownMetaFields {
		index, ok := metaFieldIndex(path)
		if !ok {
			panic("shownMetaFields names a field SessionMeta lacks: " + path)
		}
		indexes[n] = index
	}
	return indexes
}()

// rootFingerprint hashes what navigation shows of the index: the shown fields
// of every non-subagent row, in index order, and the set of subagents. A
// subagent contributes its identity and links only (ID, ParentSessionID,
// JobTreeRootSessionID, all fixed at spawn), combined order-independently
// because a subagent's autosave moves it within the index. So a subagent
// appearing or disappearing moves the fingerprint, and nothing else about a
// subagent does.
//
// It folds the resident entries directly, so a publish hashes the index
// without materializing a second whole-index row slice.
func rootFingerprint(entries []PastEntry) uint64 {
	roots := fnv.New64a()
	var subagents uint64
	for n := range entries {
		r := entries[n].Row()
		if r.IsSubagent {
			h := fnv.New64a()
			writeHashString(h, r.ID)
			writeHashString(h, r.ParentSessionID)
			writeHashString(h, r.JobTreeRootSessionID)
			subagents += h.Sum64() // commutative: independent of index order
			continue
		}
		meta := r.Meta()
		// FieldByIndex needs an addressable value; shownMetaFieldIndexes is the
		// documented input set, so the hash stays identical to the one taken
		// from a stored meta.
		v := reflect.ValueOf(&meta).Elem()
		writeHashString(roots, r.ID)
		for _, index := range shownMetaFieldIndexes {
			writeHashValue(roots, v.FieldByIndex(index))
		}
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], subagents)
	_, _ = roots.Write(b[:])
	return roots.Sum64()
}

func writeHashString(h hash.Hash64, s string) {
	_, _ = io.WriteString(h, s)
	_, _ = h.Write([]byte{0})
}

// sortedMapKeys returns a string-keyed map's keys in order, so a map hashes the
// same however it was built.
func sortedMapKeys(m reflect.Value) []reflect.Value {
	keys := m.MapKeys()
	slices.SortFunc(keys, func(a, b reflect.Value) int { return cmp.Compare(a.String(), b.String()) })
	return keys
}

func writeHashValue(h hash.Hash64, v reflect.Value) {
	var b [8]byte
	switch v.Kind() {
	case reflect.String:
		writeHashString(h, v.String())
		return
	case reflect.Bool:
		if v.Bool() {
			b[0] = 1
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		binary.LittleEndian.PutUint64(b[:], uint64(v.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		binary.LittleEndian.PutUint64(b[:], v.Uint())
	case reflect.Slice:
		binary.LittleEndian.PutUint64(b[:], uint64(v.Len())) // frames the elements
		_, _ = h.Write(b[:])
		for n := range v.Len() {
			writeHashValue(h, v.Index(n))
		}
		return
	case reflect.Float64:
		binary.LittleEndian.PutUint64(b[:], math.Float64bits(v.Float()))
	case reflect.Pointer:
		if v.IsNil() {
			_, _ = h.Write(b[:1])
			return
		}
		b[0] = 1
		_, _ = h.Write(b[:1])
		writeHashValue(h, v.Elem())
		return
	case reflect.Map:
		binary.LittleEndian.PutUint64(b[:], uint64(v.Len()))
		_, _ = h.Write(b[:])
		for _, key := range sortedMapKeys(v) {
			writeHashString(h, key.String())
			writeHashValue(h, v.MapIndex(key))
		}
		return
	case reflect.Struct:
		if t, ok := reflect.TypeAssert[time.Time](v); ok {
			binary.LittleEndian.PutUint64(b[:], uint64(t.UnixNano()))
			break
		}
		for _, field := range v.Fields() {
			writeHashValue(h, field)
		}
		return
	default:
		panic("hashed field of unsupported kind " + v.Kind().String())
	}
	_, _ = h.Write(b[:])
}
