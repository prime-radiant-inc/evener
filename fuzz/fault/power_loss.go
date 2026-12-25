package fault

import (
	"maps"
	"os"
	"path/filepath"

	"github.com/spf13/afero"
)

// PowerLossFs is an in-memory filesystem that knows what a power cut would
// leave of it: a file keeps only the bytes its last sync covered, and a
// directory is only sure of the names its own last sync covered.
type PowerLossFs struct {
	afero.Fs
	files map[string]*powerLossInode
	// names holds, for each synced directory, the files it named then.
	names map[string]map[string]*powerLossInode
}

type powerLossInode struct{ synced []byte }

type powerLossFile struct {
	afero.File
	fs *PowerLossFs
}

// NewPowerLossFs returns an empty PowerLossFs. It is for one goroutine.
func NewPowerLossFs() *PowerLossFs {
	return &PowerLossFs{
		Fs:    afero.NewMemMapFs(),
		files: map[string]*powerLossInode{},
		names: map[string]map[string]*powerLossInode{},
	}
}

func (f *PowerLossFs) opened(file afero.File, err error) (afero.File, error) {
	if err != nil {
		return nil, err
	}
	if info, statErr := file.Stat(); statErr == nil && !info.IsDir() && f.files[file.Name()] == nil {
		f.files[file.Name()] = &powerLossInode{}
	}
	return &powerLossFile{File: file, fs: f}, nil
}

// Create opens a new file whose bytes no sync covers yet.
func (f *PowerLossFs) Create(name string) (afero.File, error) { return f.opened(f.Fs.Create(name)) }

// Open opens a file or directory whose Sync the filesystem remembers.
func (f *PowerLossFs) Open(name string) (afero.File, error) { return f.opened(f.Fs.Open(name)) }

// OpenFile opens a file whose Sync the filesystem remembers.
func (f *PowerLossFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	return f.opened(f.Fs.OpenFile(name, flag, perm))
}

// Rename moves a file with the bytes its last sync covered.
func (f *PowerLossFs) Rename(oldName, newName string) error {
	if err := f.Fs.Rename(oldName, newName); err != nil {
		return err
	}
	f.files[newName] = f.files[oldName]
	delete(f.files, oldName)
	return nil
}

// Remove forgets a file.
func (f *PowerLossFs) Remove(name string) error {
	delete(f.files, name)
	return f.Fs.Remove(name)
}

func (f *powerLossFile) Sync() error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		named := map[string]*powerLossInode{}
		for path, inode := range f.fs.files {
			if filepath.Dir(path) == filepath.Clean(f.Name()) {
				named[path] = inode
			}
		}
		f.fs.names[filepath.Clean(f.Name())] = named
		return nil
	}
	data, err := afero.ReadFile(f.fs.Fs, f.Name())
	if err != nil {
		return err
	}
	f.fs.files[f.Name()].synced = data
	return nil
}

// AfterPowerLoss returns the two filesystems a cut can leave: one where every
// rename had reached the disk, and one where only the synced directory entries
// had.
func (f *PowerLossFs) AfterPowerLoss() (namesKept, namesLost afero.Fs, err error) {
	image := func(files map[string]*powerLossInode) afero.Fs {
		fs := afero.NewMemMapFs()
		for path, inode := range files {
			if writeErr := afero.WriteFile(fs, path, inode.synced, 0o644); writeErr != nil {
				err = writeErr
			}
		}
		return fs
	}
	named := map[string]*powerLossInode{}
	for _, files := range f.names {
		maps.Copy(named, files)
	}
	return image(f.files), image(named), err
}
