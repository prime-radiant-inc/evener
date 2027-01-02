//go:build linux || darwin

package transcript

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func checkIdleSourceAccess(src *os.File, info os.FileInfo) error {
	st := info.Sys().(*syscall.Stat_t)
	if st.Nlink != 1 || info.Mode() != info.Mode().Perm() {
		return ErrIdleSourceMetadata
	}
	defer runtime.KeepAlive(src)
	return checkIdleFlags(int(src.Fd()), st, ErrIdleSourceMetadata)
}

func checkIdleFiles(src, dst *os.File, source os.FileInfo) (os.FileInfo, error) {
	current, err := src.Stat()
	if err != nil {
		return nil, err
	}
	before, a := source.Sys().(*syscall.Stat_t), current.Sys().(*syscall.Stat_t)
	if !os.SameFile(source, current) || source.Size() != current.Size() || source.Mode() != current.Mode() ||
		!source.ModTime().Equal(current.ModTime()) || idleChangeTime(before) != idleChangeTime(a) ||
		before.Nlink != a.Nlink || before.Uid != a.Uid || before.Gid != a.Gid {
		return nil, errArchiveSourceChanged
	}
	stage, err := dst.Stat()
	if err != nil {
		return nil, err
	}
	b := stage.Sys().(*syscall.Stat_t)
	if err := checkIdleSourceAccess(src, current); err != nil {
		return nil, err
	}
	if b.Nlink != 1 || os.SameFile(current, stage) ||
		a.Uid != b.Uid || a.Gid != b.Gid || stage.Mode() != stage.Mode().Perm() {
		return nil, fmt.Errorf("idle archive links, ownership or special mode: %w", errors.ErrUnsupported)
	}
	defer runtime.KeepAlive(dst)
	if err := checkIdleFlags(int(dst.Fd()), b, errors.ErrUnsupported); err != nil {
		return nil, err
	}
	return stage, nil
}

const idleProvenance = "com.apple.provenance"

func prepareIdleMetadata(src, dst *os.File, source os.FileInfo) error {
	if _, err := checkIdleFiles(src, dst, source); err != nil {
		return err
	}
	attrs, err := idleAttributes(src, ErrIdleSourceMetadata)
	if err != nil {
		return err
	}
	if _, tagged := attrs[idleProvenance]; tagged {
		return checkIdleAttributes(dst, attrs)
	}
	// Inherited access controls can become effective when the stage mode widens.
	defer runtime.KeepAlive(dst)
	fd := int(dst.Fd())
	if n, err := unix.Flistxattr(fd, nil); err != nil {
		return err
	} else if n != 0 {
		return fmt.Errorf("idle archive inherited attributes: %w", errors.ErrUnsupported)
	}
	for name, value := range attrs {
		if err := unix.Fsetxattr(fd, name, []byte(value), unix.XATTR_CREATE); err != nil {
			return err
		}
	}
	return nil
}

// Bound both the list and the aggregate value bytes. ACLs, capabilities and
// Apple provenance must never be silently discarded or copied by hand.
func idleAttributes(f *os.File, refusal error) (map[string]string, error) {
	defer runtime.KeepAlive(f)
	fd := int(f.Fd())
	var names [64 << 10]byte
	n, err := unix.Flistxattr(fd, names[:])
	if errors.Is(err, unix.ERANGE) {
		return nil, fmt.Errorf("idle archive attribute names: %w", refusal)
	}
	if err != nil || n == 0 {
		return nil, err
	}
	attrs := make(map[string]string)
	var value [64 << 10]byte
	remaining := len(value)
	for name := range bytes.SplitSeq(names[:n], []byte{0}) {
		if len(name) == 0 {
			continue
		}
		key := string(name)
		provenance := runtime.GOOS == "darwin" && key == idleProvenance
		if !strings.HasPrefix(key, "user.") && !provenance {
			return nil, fmt.Errorf("idle archive extended attributes: %w", refusal)
		}
		size, err := unix.Fgetxattr(fd, key, value[:])
		if errors.Is(err, unix.ERANGE) {
			return nil, fmt.Errorf("idle archive attribute size: %w", refusal)
		}
		if err != nil {
			return nil, err
		}
		remaining -= size
		if remaining < 0 {
			return nil, fmt.Errorf("idle archive attribute size: %w", refusal)
		}
		attrs[key] = string(value[:size])
	}
	return attrs, nil
}

func finishIdleMetadata(dst *os.File, source os.FileInfo) error {
	if err := dst.Chmod(source.Mode().Perm()); err != nil {
		return err
	}
	mtime, err := unix.TimeToTimespec(source.ModTime())
	if err != nil {
		return err
	}
	defer runtime.KeepAlive(dst)
	return setIdleModTime(int(dst.Fd()), mtime)
}

func verifyIdleMetadata(src, dst *os.File, source os.FileInfo) error {
	stage, err := checkIdleFiles(src, dst, source)
	if err != nil {
		return err
	}
	want, err := idleAttributes(src, ErrIdleSourceMetadata)
	if err != nil {
		return err
	}
	if stage.Mode() != source.Mode() || !stage.ModTime().Equal(source.ModTime()) {
		return errors.New("idle archive metadata mismatch")
	}
	return checkIdleAttributes(dst, want)
}

func checkIdleAttributes(dst *os.File, want map[string]string) error {
	got, err := idleAttributes(dst, errors.ErrUnsupported)
	if err != nil {
		return err
	}
	if !maps.Equal(got, want) {
		return errors.New("idle archive metadata mismatch")
	}
	return nil
}
