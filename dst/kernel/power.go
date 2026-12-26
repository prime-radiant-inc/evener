//go:build dst

package kernel

import (
	"os"
	"path/filepath"
	"simrt"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// volatile remembers how to take back everything that programs wrote and that
// a disk need not hold yet. It follows ext4 as distributions mount it. An fsync
// makes that file durable, and with it every earlier change of names. Changes of
// names survive in the order in which they were made, and reach the disk by
// themselves within commitTime. Data takes flushTime, so a new file can survive
// without its contents, but a rename over an existing file brings them along.
//
// A lazy disk does none of these favours. It keeps what fsync(2) promises:
// "Calling fsync() does not necessarily ensure that the entry in the directory
// containing the file has also reached disk. For that an explicit fsync() on a
// file descriptor for the directory is also needed." So a rename, a removal or
// a link stays in doubt until its directory is synced, or commitTime has passed.
// One thing it does beyond the manual: a file that is synced keeps the name that
// it was created with, because every file system with a log, such as XFS or
// Btrfs, writes the creation along with the file. A program that relies on it
// loses nothing on any of them.
type volatile struct {
	names []name                   // creations, removals and renames that some disk may lose, oldest first
	made  int                      // how many there were in all
	saved int                      // the last of them that is on an ext4 disk
	data  map[[2]uint64]*unwritten // by device and inode
	order [][2]uint64
	kept  int // files kept alive in dir so far, because a removal may be taken back
	dir   string
}

const (
	commitTime = 5 * time.Second
	flushTime  = 35 * time.Second
	page       = 4096 // what a disk writes at once
)

// name is a change of names and how to take it back.
type name struct {
	n     int // counted from 1
	at    time.Time
	undo  func()
	paths []string  // what it created, removed or renamed
	file  [2]uint64 // that it created
	spare string    // the file that it removed
}

// unwritten holds the writes to one file since its last fsync.
type unwritten struct {
	fd     int
	writes []oldBytes
	again  bool // the file was emptied and written anew, which ext4 flushes early
}

// oldBytes is what a write replaced.
type oldBytes struct {
	at, size, n int64 // where, how long the file was before, how much was written
	was         []byte
	when        time.Time
	with        int // the change of names that brings it to the disk, counted from 1
}

// Volatile makes the machine's disk lose what was never synced when the power
// fails.
func (m *Machine) Volatile() {
	m.unsynced = &volatile{data: map[[2]uint64]*unwritten{}, dir: filepath.Join(m.Root, ".unsynced")}
	_ = os.MkdirAll(m.unsynced.dir, 0o700)
}

// call runs a system call that never waits, and notes how to take it back.
func (k *Kernel) call(p *Proc, nr uintptr, a [6]uintptr) (uintptr, uintptr) {
	v := p.On.unsynced
	if v == nil || !mutates(nr, a) {
		return k.do(p, nr, a)
	}
	switch int(nr) {
	case unix.SYS_FSYNC, unix.SYS_FDATASYNC:
		r, e := k.do(p, nr, a)
		if e == 0 {
			v.sync(p.realFD(int(int32(a[0]))))
		}
		return r, e
	case unix.SYS_WRITE, unix.SYS_PWRITE64, unix.SYS_FTRUNCATE:
		fd := p.realFD(int(int32(a[0])))
		if fd < 0 || !k.onDisk(p, fd) {
			return k.do(p, nr, a)
		}
		u, old := v.before(fd, int(nr), a)
		r, e := k.do(p, nr, a)
		if e == 0 && u != nil {
			if int(nr) != unix.SYS_FTRUNCATE {
				old.n = int64(r)
			}
			u.writes = append(u.writes, old)
		}
		return r, e
	case unix.SYS_OPEN:
		return k.call(p, unix.SYS_OPENAT, [6]uintptr{atFDCWD, a[0], a[1], a[2]})
	case unix.SYS_RENAME:
		return k.call(p, unix.SYS_RENAMEAT2, [6]uintptr{atFDCWD, a[0], atFDCWD, a[1], 0})
	case unix.SYS_MKDIR:
		return k.call(p, unix.SYS_MKDIRAT, [6]uintptr{atFDCWD, a[0], a[1]})
	case unix.SYS_UNLINK:
		return k.call(p, unix.SYS_UNLINKAT, [6]uintptr{atFDCWD, a[0], 0})
	case unix.SYS_RMDIR:
		return k.call(p, unix.SYS_UNLINKAT, [6]uintptr{atFDCWD, a[0], unix.AT_REMOVEDIR})
	case unix.SYS_LINK:
		return k.call(p, unix.SYS_LINKAT, [6]uintptr{atFDCWD, a[0], atFDCWD, a[1], 0})
	case unix.SYS_SYMLINK:
		return k.call(p, unix.SYS_SYMLINKAT, [6]uintptr{a[0], atFDCWD, a[1]})
	case unix.SYS_OPENAT, unix.SYS_MKDIRAT, unix.SYS_MKNODAT:
		path := k.full(p, a[0], a[1])
		var st unix.Stat_t
		existed := unix.Lstat(path, &st) == nil
		if existed && int(nr) == unix.SYS_OPENAT && a[2]&unix.O_TRUNC != 0 && st.Size > 0 {
			v.truncated(path)
		}
		r, e := k.do(p, nr, a)
		if e == 0 && !existed && strings.HasPrefix(path, k.Root) {
			v.renamed("", func() { _ = os.Remove(path) }, path)
			if unix.Lstat(path, &st) == nil {
				v.names[len(v.names)-1].file = [2]uint64{st.Dev, st.Ino}
			}
		}
		return r, e
	case unix.SYS_UNLINKAT:
		path := k.full(p, a[0], a[1])
		spare := v.spare(path)
		r, e := k.do(p, nr, a)
		if e != 0 {
			v.drop(spare)
			return r, e
		}
		v.renamed(spare, func() {
			if a[2]&unix.AT_REMOVEDIR != 0 {
				_ = os.Mkdir(path, 0o700)
			} else if spare != "" {
				_ = os.Rename(spare, path)
			}
		}, path)
		return r, e
	case unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2, unix.SYS_LINKAT:
		from, to := k.full(p, a[0], a[1]), k.full(p, a[2], a[3])
		link := int(nr) == unix.SYS_LINKAT
		var u *unwritten
		if _, err := os.Lstat(to); err == nil && !link {
			u = v.at(from)
		}
		spare := v.spare(to)
		r, e := k.do(p, nr, a)
		if e != 0 {
			v.drop(spare)
			return r, e
		}
		paths := []string{to, from}
		if link {
			paths = paths[:1]
		}
		v.renamed(spare, func() {
			if link {
				_ = os.Remove(to)
				return
			}
			_ = os.Rename(to, from)
			if spare != "" {
				_ = os.Rename(spare, to)
			}
		}, paths...)
		if u != nil {
			for i := range u.writes {
				if u.writes[i].with == 0 {
					u.writes[i].with = v.made
				}
			}
		}
		return r, e
	case unix.SYS_SYMLINKAT:
		path := k.full(p, a[1], a[2])
		r, e := k.do(p, nr, a)
		if e == 0 {
			v.renamed("", func() { _ = os.Remove(path) }, path)
		}
		return r, e
	}
	return k.do(p, nr, a)
}

func (v *volatile) renamed(spare string, undo func(), paths ...string) {
	v.made++
	for i, path := range paths {
		paths[i] = filepath.Clean(path)
	}
	v.names = append(v.names, name{n: v.made, at: time.Now(), undo: undo, paths: paths, spare: spare})
}

// settle makes those changes final that sure picks, and every earlier one of the
// same names or of a directory above them, without which they could not be.
func (v *volatile) settle(sure func(x name) bool) {
	var on []string // what is on the disk
	related := func(x name) bool {
		return slices.ContainsFunc(x.paths, func(path string) bool {
			return slices.ContainsFunc(on, func(other string) bool { return under(path, other) || under(other, path) })
		})
	}
	for i, x := range slices.Backward(v.names) {
		if sure(x) || related(x) {
			on = append(on, x.paths...)
			v.drop(x.spare)
			v.names[i].undo = nil
		}
	}
	v.names = slices.DeleteFunc(v.names, func(x name) bool { return x.undo == nil })
}

// at returns the record of the file at path, or nil if all of it is on the disk.
func (v *volatile) at(path string) *unwritten {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil {
		return nil
	}
	return v.data[[2]uint64{st.Dev, st.Ino}]
}

// full is the whole path that a path argument names.
func (k *Kernel) full(p *Proc, dirfd, ptr uintptr) string {
	path, whole := k.path(p, dirfd, ptr)
	if !whole {
		path = k.fdPath(p, int(int32(dirfd)), path)
	}
	return strings.Clone(path)
}

func fileID(fd int) (id [2]uint64, size int64, ok bool) {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return id, 0, false
	}
	return [2]uint64{st.Dev, st.Ino}, st.Size, true
}

// file returns the record of the file open at fd, which it can write to by
// itself: the program may have opened it for appending or under a name that
// changes later.
func (v *volatile) file(fd int) (*unwritten, int64) {
	id, size, ok := fileID(fd)
	if !ok {
		return nil, 0
	}
	u := v.data[id]
	if u == nil {
		own, err := unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, 0
		}
		u = &unwritten{fd: own}
		v.data[id] = u
		v.order = append(v.order, id)
	}
	return u, size
}

func (v *volatile) before(fd, nr int, a [6]uintptr) (*unwritten, oldBytes) {
	u, size := v.file(fd)
	if u == nil {
		return nil, oldBytes{}
	}
	old := oldBytes{size: size, when: time.Now()}
	upTo := size
	switch nr {
	case unix.SYS_FTRUNCATE:
		old.at = min(int64(a[1]), size)
	case unix.SYS_PWRITE64:
		old.at = int64(a[3])
		upTo = min(size, old.at+int64(a[2]))
	default:
		if how, _ := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); how&unix.O_APPEND != 0 {
			old.at = size
		} else {
			old.at, _ = unix.Seek(fd, 0, unix.SEEK_CUR)
		}
		upTo = min(size, old.at+int64(a[2]))
	}
	if upTo > old.at {
		old.was = make([]byte, upTo-old.at)
		_, _ = unix.Pread(u.fd, old.was, old.at)
	}
	return u, old
}

func (v *volatile) truncated(path string) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	if u, old := v.before(fd, unix.SYS_FTRUNCATE, [6]uintptr{}); u != nil {
		u.writes = append(u.writes, old)
		u.again = true
	}
}

// spare keeps the file at path under a second name until its removal is final.
func (v *volatile) spare(path string) string {
	v.kept++
	to := filepath.Join(v.dir, strconv.Itoa(v.kept))
	if os.Link(path, to) != nil {
		return ""
	}
	return to
}

func (v *volatile) drop(spare string) {
	if spare != "" {
		_ = os.Remove(spare)
	}
}

// all makes every change of names final.
func (v *volatile) all() {
	v.saved = v.made
	v.settle(func(name) bool { return true })
}

func (v *volatile) sync(fd int) {
	v.saved = v.made
	id, _, ok := fileID(fd)
	dir := ""
	if !ok {
		dir, _ = os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	}
	v.settle(func(x name) bool {
		return time.Since(x.at) > commitTime || ok && x.file == id ||
			slices.ContainsFunc(x.paths, func(path string) bool { return filepath.Dir(path) == dir })
	})
	if ok {
		if u := v.data[id]; u != nil {
			_ = unix.Close(u.fd)
			delete(v.data, id)
		}
	}
}

// lose takes back a part of what need not be on the disk, lazy or like ext4.
func (v *volatile) lose(lazy bool) (names, writes int) {
	between := func(from, to int) int { // how many survive: sure ones, and any number of the others
		switch simrt.Draw() % 3 {
		case 0:
			return from
		case 1:
			return to
		}
		return from + int(simrt.Draw()%uint64(to-from+1))
	}
	open := v.names
	if !lazy {
		open = slices.DeleteFunc(slices.Clone(open), func(x name) bool { return x.n <= v.saved })
	}
	sure := 0
	for sure < len(open) && time.Since(open[sure].at) > commitTime {
		sure++
	}
	stay := between(sure, len(open))
	for _, x := range slices.Backward(open[stay:]) {
		x.undo()
		names++
	}
	if stay > 0 {
		v.saved = open[stay-1].n
	}
	for _, id := range v.order {
		u := v.data[id]
		if u == nil {
			continue
		}
		delete(v.data, id)
		soon := flushTime
		if u.again && !lazy {
			soon = commitTime
		}
		sure := 0
		for i, w := range u.writes {
			if time.Since(w.when) > soon || !lazy && w.with != 0 && w.with <= v.saved {
				sure = i + 1
			}
		}
		stay := between(sure, len(u.writes))
		for i := len(u.writes) - 1; i >= stay; i-- {
			w := u.writes[i]
			if len(w.was) > 0 {
				_, _ = unix.Pwrite(u.fd, w.was, w.at)
			}
			size := w.size
			if pages := (w.at+w.n-1)/page - w.at/page; i == stay && w.at == w.size && pages > 0 && simrt.Draw()&1 != 0 {
				size = (w.at/page + 1 + int64(simrt.Draw()%uint64(pages))) * page // it was half done
			}
			_ = unix.Ftruncate(u.fd, size)
			writes++
		}
		_ = unix.Close(u.fd)
	}
	v.order, v.names, v.kept, v.saved = nil, nil, 0, v.made
	_ = os.RemoveAll(v.dir)
	_ = os.MkdirAll(v.dir, 0o700)
	return names, writes
}
