package transcript

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Run with -- idle-provenance /path/to/tagged-file on APFS. Darwin protects
// the attribute from manual creation, so seed a disposable clone only.
func TestIdleProvenance(t *testing.T) {
	if flag.Arg(0) != "idle-provenance" {
		t.Skip("requires a provenance-bearing APFS file")
	}
	t.Parallel()
	src, err := os.Open(flag.Arg(1))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var buf [4096]byte
	n, err := unix.Fgetxattr(int(src.Fd()), idleProvenance, buf[:])
	if err != nil || n == 0 {
		t.Fatalf("provenance length=%d: %v", n, err)
	}
	path := filepath.Join(t.TempDir(), sharedFileHeader.SessionID+".transcript.jsonl")
	if err := unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, path, 0); err != nil {
		t.Fatal(err)
	}
	_, plain := idleProcessFixture(t)
	if err := os.WriteFile(path, plain, 0o600); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	check := func() {
		t.Helper()
		var got [4096]byte
		size, err := unix.Getxattr(path, idleProvenance, got[:])
		if err != nil || size != n || !bytes.Equal(got[:size], buf[:n]) || !bytes.Equal(idleLogicalBytes(t, path), plain) {
			t.Fatalf("provenance or logical bytes changed: size=%d err=%v", size, err)
		}
	}
	check()
	requireIdleConversion(t, path, true)
	check()
	w, _, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	check()
	if !bytes.Equal(idleBytes(t, path), plain) {
		t.Fatal("restore changed physical bytes")
	}
}

func TestIdleOversizedSourceAttribute(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src, dst := metadataFile(t, dir), metadataFile(t, dir)
	if err := unix.Fsetxattr(int(src.Fd()), "user.large", make([]byte, 65537), unix.XATTR_CREATE); err != nil {
		t.Fatal(err)
	}
	if err := prepareIdleMetadata(src, dst, metadataStat(t, src)); !errors.Is(err, ErrIdleSourceMetadata) {
		t.Fatalf("oversized source attribute: %v", err)
	}
}

// Run the test binary with -- idle-apfs /private/.../IdleArchiveProof on a
// fresh 128 MiB idle-apfs.dmg in the same private directory as its mount.
// Reattach that image read-only and repeat with -- idle-apfs-readonly.
func TestIdleArchiveAPFS(t *testing.T) {
	readOnly := flag.Arg(0) == "idle-apfs-readonly"
	if !readOnly && flag.Arg(0) != "idle-apfs" {
		t.Skip("requires a disposable APFS image")
	}
	if flag.NArg() != 2 || os.Args[len(os.Args)-3] != "--" {
		t.Fatal("expected -- idle-apfs[-readonly] MOUNT")
	}
	volume := requireIdleAPFS(t, flag.Arg(1), readOnly)
	if !readOnly {
		if err := os.Mkdir("proof", 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir("proof")
	var fs unix.Statfs_t
	if err := unix.Statfs(".", &fs); err != nil || fs.Fsid != volume {
		t.Fatalf("proof directory outside verified image: %v", err)
	}
	const path = "history.jsonl"
	if readOnly {
		before := time.Now().Add(-time.Hour)
		if ok, err := IdleCandidate(path, before); !ok || err != nil {
			t.Fatalf("expected the recovered idle history: %v", err)
		}
		info, plain := idleStat(t, path), idleBytes(t, path)
		changed, err := new(IdleBatch).ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, before, publishIdle)
		if changed || !errors.Is(err, unix.EROFS) || !os.SameFile(info, idleStat(t, path)) || !bytes.Equal(plain, idleBytes(t, path)) {
			t.Fatalf("read-only publication: changed=%t, err=%v", changed, err)
		}
		return
	}

	w, err := NewWriter(path, sharedFileHeader)
	if err != nil {
		t.Fatal(err)
	}
	const records = 6
	text := strings.Repeat("a", 4<<20)
	for range records {
		idleRecord(t, w, text)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	plain := idleBytes(t, path)
	requireIdleConversion(t, path, true)
	cold, raw := idleStat(t, path), idleBytes(t, path)

	// Closing the unlinked filler releases the blocks even on test failure.
	f, err := os.CreateTemp(".", "occupied-")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Remove(f.Name()); err != nil {
		t.Fatal(err)
	}
	available := func() int64 {
		t.Helper()
		var fs unix.Statfs_t
		if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil || fs.Fsid != volume {
			t.Fatalf("filler outside verified image: %v", err)
		}
		return int64(fs.Bavail) * int64(fs.Bsize)
	}
	// Leave room for metadata and the restore stage, but not its 24 MiB reservation.
	fill := available() - 12<<20
	if fill < 1 || fill > 116<<20 {
		t.Fatalf("unsafe filler size: %d", fill)
	}
	if _, err := io.CopyN(f, rand.Reader, fill); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	free := available()
	t.Logf("plain=%d archive=%d filler=%d available=%d", len(plain), len(raw), fill, free)
	if free < 1<<20 || free >= int64(len(plain)) {
		t.Fatal("insufficient pressure or no margin for metadata")
	}
	w, _, err = OpenWriterForSession(path, sharedFileHeader.SessionID)
	if w != nil || !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("writer admitted=%t, restore error=%v", w != nil, err)
	}
	if !os.SameFile(cold, idleStat(t, path)) || !bytes.Equal(raw, idleBytes(t, path)) || !bytes.Equal(plain, idleLogicalBytes(t, path)) {
		t.Fatal("restore changed the archive or logical history")
	}
	if _, err := os.Lstat(restoreStagePath(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore stage not cleaned up: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	w = openSharedFileWriter(t, path)
	late := idleRecord(t, w, "late")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got := idleBytes(t, path)
	if !bytes.HasPrefix(got, plain) || late.Seq != records || late.Offset != int64(len(plain)) || late.Offset+late.Length != int64(len(got)) {
		t.Fatal("retry did not restore the exact bytes and append once")
	}
	ageIdleFile(t, path)
}

func requireIdleAPFS(t *testing.T, mount string, readOnly bool) unix.Fsid {
	t.Helper()
	if canonical, err := filepath.EvalSymlinks(mount); err != nil || canonical != mount || !filepath.IsAbs(mount) || filepath.Base(mount) != "IdleArchiveProof" {
		t.Fatalf("expected canonical IdleArchiveProof mount: %v", err)
	}
	parent := filepath.Dir(mount)
	image := filepath.Join(parent, "idle-apfs.dmg")
	var st unix.Stat_t
	if err := unix.Stat(parent, &st); err != nil || os.Geteuid() == 0 || int(st.Uid) != os.Geteuid() || st.Mode&0o777 != 0o700 {
		t.Fatalf("expected a private parent owned by the non-root caller: %v", err)
	}
	if err := unix.Lstat(image, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || st.Nlink != 1 || st.Size < 127<<20 || st.Size > 130<<20 {
		t.Fatalf("expected a private 128 MiB image: size=%d, err=%v", st.Size, err)
	}
	if age := time.Since(time.Unix(st.Btim.Sec, st.Btim.Nsec)); age < 0 || age > 15*time.Minute {
		t.Fatalf("expected a fresh image: age=%v", age)
	}
	// Pin all relative writes to the mounted directory, not its name.
	t.Chdir(mount)
	var fs unix.Statfs_t
	if err := unix.Statfs(".", &fs); err != nil {
		t.Fatal(err)
	}
	size := fs.Blocks * uint64(fs.Bsize)
	if unix.ByteSliceToString(fs.Fstypename[:]) != "apfs" || unix.ByteSliceToString(fs.Mntonname[:]) != mount ||
		(fs.Flags&unix.MNT_RDONLY != 0) != readOnly || size < 112<<20 || size > 128<<20 || (!readOnly && fs.Bavail*uint64(fs.Bsize) < 96<<20) {
		t.Fatalf("expected a fresh private APFS mount: size=%d, flags=%#x", size, fs.Flags)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{parent, home} {
		var other unix.Statfs_t
		if err := unix.Statfs(dir, &other); err != nil || fs.Fsid == other.Fsid {
			t.Fatalf("cannot establish separate volume: %v", err)
		}
		if dir == parent && other.Bavail*uint64(other.Bsize) < 1<<30 {
			t.Fatal("insufficient space on image backing volume")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/hdiutil", "info", "-plist")
	cmd.WaitDelay = time.Second
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Dict idlePlist `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &info); err != nil {
		t.Fatal(err)
	}
	for _, img := range info.Dict.get("images").Items {
		if img.get("image-path").Text != image || img.get("owner-uid").Text != strconv.Itoa(os.Geteuid()) {
			continue
		}
		for _, dev := range img.get("system-entities").Items {
			if dev.get("mount-point").Text == mount && dev.get("dev-entry").Text == unix.ByteSliceToString(fs.Mntfromname[:]) {
				return fs.Fsid
			}
		}
	}
	t.Fatal("hdiutil did not associate the mounted device with the private image")
	return unix.Fsid{}
}

// XML plist dictionaries alternate keys and values. Match the mount and
// device within one entity of the expected image, never across images.
type idlePlist struct {
	XMLName xml.Name
	Text    string      `xml:",chardata"`
	Items   []idlePlist `xml:",any"`
}

func (p idlePlist) get(key string) idlePlist {
	for i := 0; i+1 < len(p.Items); i += 2 {
		if p.Items[i].XMLName.Local == "key" && p.Items[i].Text == key {
			return p.Items[i+1]
		}
	}
	return idlePlist{}
}
