// Package htmlapps retains immutable displays in the owning project's private Git store.
package htmlapps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/apptranscript"
)

const MaxBytes = 1 << 20

var (
	ErrInvalid   = errors.New("invalid_input")
	ErrOversized = errors.New("oversized_content")
	ErrChanged   = errors.New("source_changed")
	ErrOwner     = errors.New("unavailable_owner")
	ErrStorage   = errors.New("storage_failure")
)

type Display struct {
	Version     int    `json:"version"`
	DisplayID   string `json:"display_id"`
	SnapshotRef string `json:"snapshot_ref"`
	Path        string `json:"path"`
	BlobOID     string `json:"blob_oid"`
	SizeBytes   int    `json:"size_bytes"`
}

var urlScheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)

func validPath(p string) bool {
	return fs.ValidPath(p) && !strings.ContainsAny(p, "\\\x00") && !urlScheme.MatchString(p) && strings.EqualFold(filepath.Ext(p), ".html")
}

func git(ctx context.Context, repo string, in []byte, args ...string) ([]byte, error) {
	return gitCommand(ctx, repo, in, args...).Output()
}

func gitCommand(ctx context.Context, repo string, in []byte, args ...string) *exec.Cmd {
	base := []string{"--git-dir=" + filepath.Base(repo), "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsync=all", "-c", "gc.auto=0"}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Dir = filepath.Dir(repo)
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ATTR_NOSYSTEM=1", "GIT_NO_REPLACE_OBJECTS=1", "HOME=" + os.DevNull, "LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(in)
	return cmd
}

func repoCheck(repo string) error {
	fi, err := os.Lstat(repo)
	if err == nil && (!fi.IsDir() || fi.Mode().Perm()&0077 != 0) {
		return ErrStorage
	}
	return err
}

func ensureRepo(ctx context.Context, repo string) error {
	if err := repoCheck(repo); err == nil {
		return fsatomic.SyncDir(filepath.Dir(repo))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(repo), ".html-apps-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if _, err = git(ctx, tmp, nil, "init", "--bare", "--template=", "--quiet"); err != nil {
		return err
	}
	if err = os.Rename(tmp, repo); err != nil {
		if err := repoCheck(repo); err != nil {
			return err
		}
	}
	return fsatomic.SyncDir(filepath.Dir(repo))
}

func location(root, session, id string) (string, string, error) {
	if !filepath.IsAbs(root) || schema.ValidateSessionID(session) != nil {
		return "", "", ErrOwner
	}
	if len(id) != 64 || strings.ToLower(id) != id {
		return "", "", ErrInvalid
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", "", ErrInvalid
	}
	return filepath.Join(root, "html-apps.git"), "refs/evener/displays/" + session + "/" + id, nil
}

// Only ask Git to inflate a blob after checking its uncompressed size. The
// full object name is resolved first so the size and data reads cannot race a ref.
func blob(ctx context.Context, repo, name string, limit int) (string, []byte, error) {
	raw, err := git(ctx, repo, nil, "rev-parse", "--verify", name)
	if err != nil {
		return "", nil, ErrStorage
	}
	oid := strings.TrimSpace(string(raw))
	// Only a clean batch missing record means absence. Git can also report
	// missing alongside diagnostics for a corrupt object.
	size, err := gitCommand(ctx, repo, raw, "cat-file", "--batch-check=%(objectsize)").CombinedOutput()
	if err != nil {
		return "", nil, ErrStorage
	}
	if string(size) == oid+" missing\n" {
		return oid, nil, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(size)))
	if err != nil || n < 0 || n > limit {
		return "", nil, ErrStorage
	}
	b, err := git(ctx, repo, nil, "cat-file", "blob", oid)
	if err != nil || len(b) != n {
		return "", nil, ErrStorage
	}
	if b == nil {
		b = []byte{} // A valid empty blob still seeds a draft.
	}
	return oid, b, nil
}

// Read resolves only a display pinned for session, never an arbitrary object expression.
func Read(ctx context.Context, root, session, id string) (Display, []byte, error) {
	repo, ref, err := location(root, session, id)
	if err != nil {
		return Display{}, nil, err
	}
	d, b, err := readTree(ctx, repo, ref, id)
	if err != nil || b == nil {
		return Display{}, nil, ErrStorage
	}
	return d, b, nil
}

func readTree(ctx context.Context, repo, ref, id string) (Display, []byte, error) {
	_, raw, err := blob(ctx, repo, ref+":display.json", 64<<10)
	if err != nil {
		return Display{}, nil, ErrStorage
	}
	var d Display
	if json.Unmarshal(raw, &d) != nil || d.Version != 1 || d.DisplayID != id || d.SnapshotRef != "html:"+id || !validPath(d.Path) || d.SizeBytes < 0 || d.SizeBytes > MaxBytes {
		return Display{}, nil, ErrStorage
	}
	oid, data, err := blob(ctx, repo, ref+":source.html", MaxBytes)
	if err != nil || oid != d.BlobOID || data != nil && len(data) != d.SizeBytes {
		return Display{}, nil, ErrStorage
	}
	return d, data, nil
}

// Publish records a create-only ref to a tree containing both the metadata and
// source. A replay resolves the winner before asking the environment for bytes.
func Publish(ctx context.Context, root, session, call, path string, open func(string) (*os.File, error)) (Display, error) {
	if call == "" || !validPath(path) {
		return Display{}, ErrInvalid
	}
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(session+"\x00"+call)))
	repo, ref, err := location(root, session, id)
	if err != nil {
		return Display{}, err
	}
	if err = ensureRepo(ctx, repo); err != nil {
		return Display{}, ErrStorage
	}
	if _, err = git(ctx, repo, nil, "show-ref", "--verify", "--quiet", ref); err == nil {
		d, _, err := Read(ctx, root, session, id)
		return d, err
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return Display{}, ErrStorage
	}
	f, err := open(path)
	if err != nil {
		return Display{}, err
	}
	defer func() { _ = f.Close() }()
	before, err := f.Stat()
	if err != nil {
		return Display{}, err
	}
	if !before.Mode().IsRegular() {
		return Display{}, ErrInvalid
	}
	if before.Size() > MaxBytes {
		return Display{}, ErrOversized
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil {
		return Display{}, err
	}
	if len(data) > MaxBytes {
		return Display{}, ErrOversized
	}
	after, err := f.Stat()
	if err != nil {
		return Display{}, err
	}
	if int64(len(data)) != before.Size() || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || apptranscript.FileChangeIdentity(before) != apptranscript.FileChangeIdentity(after) {
		return Display{}, ErrChanged
	}
	if !utf8.Valid(data) {
		return Display{}, ErrInvalid
	}
	hash := func(b []byte) (string, error) {
		v, err := git(ctx, repo, b, "hash-object", "-w", "--stdin", "--no-filters")
		return strings.TrimSpace(string(v)), err
	}
	oid, err := hash(data)
	if err != nil {
		return Display{}, ErrStorage
	}
	d := Display{1, id, "html:" + id, path, oid, len(data)}
	meta, _ := json.Marshal(d)
	moid, err := hash(meta)
	if err != nil {
		return Display{}, ErrStorage
	}
	tree, err := git(ctx, repo, fmt.Appendf(nil, "100644 blob %s\tdisplay.json\n100644 blob %s\tsource.html\n", moid, oid), "mktree")
	if err != nil {
		return Display{}, ErrStorage
	}
	if _, err = git(ctx, repo, nil, "update-ref", ref, strings.TrimSpace(string(tree)), ""); err != nil {
		winner, _, readErr := Read(ctx, root, session, id)
		return winner, readErr
	}
	return d, nil
}

// Inherit pins the validated parent tree even when its source blob is missing.
// A nil draft means the source is unavailable, distinct from an empty file.
func Inherit(ctx context.Context, root, parent, child string, recorded Display) ([]byte, error) {
	repo, src, err := location(root, parent, recorded.DisplayID)
	if err != nil {
		return nil, err
	}
	_, dst, err := location(root, child, recorded.DisplayID)
	if err != nil {
		return nil, err
	}
	oid, err := git(ctx, repo, nil, "rev-parse", "--verify", src+"^{tree}")
	if err != nil {
		return nil, ErrStorage
	}
	tree := strings.TrimSpace(string(oid))
	d, b, err := readTree(ctx, repo, tree, recorded.DisplayID)
	if err != nil {
		return nil, err
	}
	if d != recorded {
		return nil, ErrInvalid
	}
	if _, err = git(ctx, repo, nil, "update-ref", dst, tree, ""); err != nil {
		saved, rerr := git(ctx, repo, nil, "rev-parse", "--verify", dst)
		if rerr != nil || !bytes.Equal(saved, oid) {
			return nil, ErrStorage
		}
	}
	return b, nil
}

// ReleaseSession is called after confirmed deletion has removed the resumable
// session. Git's normal reachability rules preserve trees pinned by any fork.
func ReleaseSession(ctx context.Context, root, session string) error {
	if !filepath.IsAbs(root) || schema.ValidateSessionID(session) != nil {
		return ErrOwner
	}
	repo := filepath.Join(root, "html-apps.git")
	if _, err := os.Lstat(repo); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return deleteDisplayRefs(ctx, repo, "refs/evener/displays/"+session+"/", nil)
}

// deleteDisplayRefs drops the refs under prefix that shouldDelete selects, all
// of them when shouldDelete is nil, and only while each still points at the
// listed object, so a concurrent publication survives a stale list.
func deleteDisplayRefs(ctx context.Context, repo, prefix string, shouldDelete func(string) bool) error {
	out, err := git(ctx, repo, nil, "for-each-ref", "--format=%(refname) %(objectname)", prefix)
	if err != nil {
		return ErrStorage
	}
	var commands bytes.Buffer
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		ref, oid, ok := strings.Cut(line, " ")
		if ok && (shouldDelete == nil || shouldDelete(ref)) {
			fmt.Fprintf(&commands, "delete %s %s\n", ref, oid)
		}
	}
	if commands.Len() == 0 {
		return nil
	}
	if _, err := git(ctx, repo, commands.Bytes(), "update-ref", "--stdin"); err != nil {
		return ErrStorage
	}
	return nil
}

// Collect prunes each store the state glob finds, keeping every object a
// retained ref pins; the two-week prune grace protects in-flight publications.
func Collect(ctx context.Context, glob string) error {
	repos, err := filepath.Glob(filepath.Join(glob, "html-apps.git"))
	errs := []error{err}
	for _, repo := range repos {
		fi, err := os.Lstat(filepath.Dir(repo))
		if err != nil || !fi.IsDir() {
			continue
		}
		if err = repoCheck(repo); err == nil {
			err = releaseConfirmedDeleted(ctx, repo)
			if err == nil {
				_, err = git(ctx, repo, nil, "prune", "--expire=2.weeks.ago")
			}
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// releaseConfirmedDeleted drops the display refs of sessions whose deletion
// committed but whose pin cleanup could not finish, as when the shared store
// was unreadable at deletion time. Only positive local evidence releases a
// pin: a regular tombstone exists and the metadata is definitely gone. A
// tombstone beside surviving metadata is a resumable session, and metadata
// absence without a tombstone is not a deletion, so neither releases anything.
func releaseConfirmedDeleted(ctx context.Context, repo string) error {
	sessionsDir := schema.SessionsDir(filepath.Dir(repo))
	// Deletion evidence must come from this bucket. A sessions directory that
	// resolves somewhere else describes other sessions, so it proves nothing.
	fi, err := os.Lstat(sessionsDir)
	if err == nil && fi.IsDir() {
		return deleteDisplayRefs(ctx, repo, "refs/evener/displays/", func(ref string) bool {
			session, ok := strings.CutPrefix(ref, "refs/evener/displays/")
			if !ok {
				return false
			}
			session, _, ok = strings.Cut(session, "/")
			return ok && schema.ValidateSessionID(session) == nil && confirmedDeleted(sessionsDir, session)
		})
	}
	return nil
}

func confirmedDeleted(sessionsDir, session string) bool {
	tombstone, err := os.Lstat(filepath.Join(sessionsDir, session+schema.SessionMetaTombstoneSuffix))
	if err != nil || !tombstone.Mode().IsRegular() {
		return false
	}
	// Lstat: a dangling metadata link still exists, so it is not absence.
	_, err = os.Lstat(filepath.Join(sessionsDir, session+schema.SessionMetaSuffix))
	return errors.Is(err, fs.ErrNotExist)
}
