package daemonprocess

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

func transcriptPIDs(ctx context.Context) ([]int, error) {
	// A growing table returns ENOMEM. Let the caller retry with cancellation
	// rather than looping inside SysctlKinfoProcSlice.
	data, err := unix.SysctlRaw("kern.proc.uid", os.Geteuid())
	if err != nil {
		return nil, err
	}
	if len(data)%unix.SizeofKinfoProc != 0 {
		return nil, errTranscriptVisibility
	}
	const offset = unsafe.Offsetof(unix.KinfoProc{}.Proc) + unsafe.Offsetof(unix.ExternProc{}.P_pid)
	pids := make([]int, 0, len(data)/unix.SizeofKinfoProc)
	for len(data) != 0 {
		pids = append(pids, int(binary.NativeEndian.Uint32(data[offset:])))
		data = data[unix.SizeofKinfoProc:]
	}
	return pids, ctx.Err()
}

func transcriptLocalUser(pid int) (bool, error) {
	info, err := darwinReadInfo(pid, darwinBSDInfo, 136)
	if err != nil {
		return false, err
	}
	// kern.proc.uid selected this user. Changed credentials are uncertain.
	if int(binary.NativeEndian.Uint32(info[20:])) != os.Geteuid() {
		return false, errTranscriptVisibility
	}
	return true, nil
}

type transcriptImageID [16]byte

func transcriptRunningID(pid int) (transcriptImageID, error) {
	info, err := darwinReadInfo(pid, darwinUniqueInfo, 56)
	if err != nil {
		return transcriptImageID{}, err
	}
	// proc_uniqidentifierinfo.p_uuid is the kernel's main executable UUID.
	return transcriptImageID(info[:16]), nil
}

func transcriptOpenImage(pid int, _ transcriptImageID) (*os.File, error) {
	const procPIDPathInfo = 11
	var path [4 * unix.PathMax]byte
	// PROC_PIDPATHINFO can return zero on success. Use the NUL-terminated
	// absolute path in the output buffer, not the syscall's return value.
	_, err := darwinProcCall(darwinPIDInfo, pid, procPIDPathInfo, 0, path[:])
	name := unix.ByteSliceToString(path[:])
	if err != nil || path[0] != '/' || len(name) == len(path) {
		return nil, errTranscriptVisibility
	}
	// The path only locates a candidate. Never follow a substituted symlink
	// or wait on a FIFO. Classification requires the matching LC_UUID.
	return os.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

// debug/buildinfo opens the Mach-O again after we verify its UUID. Both
// parsers eagerly read the symbol and string tables. Reuse large reads once
// within this image so the tables count only once against the probe budget.
type transcriptMachReader struct {
	io.ReaderAt
	tables map[int64][]byte
}

func (r *transcriptMachReader) ReadAt(b []byte, off int64) (int, error) {
	if data, ok := r.tables[off]; ok && len(data) == len(b) {
		delete(r.tables, off)
		return copy(b, data), nil
	}
	n, err := r.ReaderAt.ReadAt(b, off)
	if err == nil && n == len(b) && n >= 16<<10 {
		r.tables[off] = bytes.Clone(b)
	}
	return n, err
}

func transcriptClassify(r io.ReaderAt, id transcriptImageID) transcriptClass {
	if id == (transcriptImageID{}) {
		return transcriptUnknown
	}
	r = &transcriptMachReader{r, make(map[int64][]byte)}
	fat, err := macho.NewFatFile(r)
	if errors.Is(err, macho.ErrNotFat) {
		image, err := macho.NewFile(r)
		if err == nil && transcriptUUIDMatches(image, id) {
			return transcriptMachClass(r, image)
		}
	} else if err == nil {
		for _, arch := range fat.Arches {
			if transcriptUUIDMatches(arch.File, id) {
				return transcriptMachClass(io.NewSectionReader(r, int64(arch.Offset), int64(arch.Size)), arch.File)
			}
		}
	}
	return transcriptUnknown
}

func transcriptUUIDMatches(image *macho.File, id transcriptImageID) bool {
	const lcUUID = 0x1b
	for _, load := range image.Loads {
		raw := load.Raw()
		if len(raw) == 24 && image.ByteOrder.Uint32(raw) == lcUUID {
			return transcriptImageID(raw[8:]) == id
		}
	}
	return false
}

func transcriptMachClass(r io.ReaderAt, image *macho.File) transcriptClass {
	if image.Type != macho.TypeExec || image.Section("__text") == nil {
		return transcriptUnknown
	}
	if image.Section("__go_buildinfo") == nil && image.Section("__gopclntab") == nil {
		return transcriptUnrelated
	}
	return transcriptGoClass(r)
}

func transcriptArguments(pid int) ([]string, error) {
	args, _, err := transcriptLaunchData(pid)
	return args, err
}

func transcriptEnvironment(pid int) ([]byte, error) {
	_, env, err := transcriptLaunchData(pid)
	return env, err
}

func transcriptLaunchData(pid int) ([]string, []byte, error) {
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, nil, err
	}
	return darwinArguments(data)
}

func transcriptOwnsLog(t Target) (bool, error) { return darwinOwnsLog(t.PID, t) }
