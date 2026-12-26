package schema

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/spf13/afero"
)

// metaFaultFs fails one kind of filesystem call, leaving the rest to the
// wrapped filesystem.
type metaFaultFs struct {
	afero.Fs
	mkdirErr  error
	openErr   error
	createErr error
	writeErr  error
	renameErr error
}

func (fs metaFaultFs) MkdirAll(path string, perm os.FileMode) error {
	if fs.mkdirErr != nil {
		return fs.mkdirErr
	}
	return fs.Fs.MkdirAll(path, perm)
}

func (fs metaFaultFs) Open(name string) (afero.File, error) {
	if fs.openErr != nil {
		return nil, fs.openErr
	}
	return fs.Fs.Open(name)
}

func (fs metaFaultFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if fs.createErr != nil {
		return nil, fs.createErr
	}
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil || fs.writeErr == nil {
		return file, err
	}
	return metaFaultFile{File: file, writeErr: fs.writeErr}, nil
}

func (fs metaFaultFs) Rename(oldname, newname string) error {
	if fs.renameErr != nil {
		return fs.renameErr
	}
	return fs.Fs.Rename(oldname, newname)
}

type metaFaultFile struct {
	afero.File
	writeErr error
}

func (f metaFaultFile) Write([]byte) (int, error) { return 0, f.writeErr }

// sessionsDirNames lists what is in the sessions directory, so a test can see
// that a failed save left neither a partial file nor a temporary one.
func sessionsDirNames(t *testing.T, fs afero.Fs, dir string) []string {
	t.Helper()
	entries, err := afero.ReadDir(fs, SessionsDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A failed save reports the filesystem's error and leaves the saved file whole
// with no temporary file beside it.
func TestSessionMetaSaveFailureKeepsTheSavedFileAndLeavesNoTemporaryFile(t *testing.T) {
	const dir = "/state"
	for name, tc := range map[string]struct {
		fault func(afero.Fs, error) afero.Fs
	}{
		"create temporary file": {fault: func(fs afero.Fs, err error) afero.Fs { return metaFaultFs{Fs: fs, createErr: err} }},
		"write temporary file":  {fault: func(fs afero.Fs, err error) afero.Fs { return metaFaultFs{Fs: fs, writeErr: err} }},
		"rename over the file":  {fault: func(fs afero.Fs, err error) afero.Fs { return metaFaultFs{Fs: fs, renameErr: err} }},
	} {
		t.Run(name, func(t *testing.T) {
			sentinel := errors.New("injected fault")
			base := afero.NewMemMapFs()
			if err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID, Name: "saved"}); err != nil {
				t.Fatal(err)
			}
			namesBefore := sessionsDirNames(t, base, dir)

			err := SaveSessionMetaWithFS(tc.fault(base, sentinel), dir, SessionMeta{ID: powerLossSessionID, Name: "replacement"})
			if !errors.Is(err, sentinel) {
				t.Fatalf("save = %v, want the injected fault", err)
			}
			if names := sessionsDirNames(t, base, dir); !slices.Equal(names, namesBefore) {
				t.Fatalf("sessions directory = %q after the failed save, want %q", names, namesBefore)
			}
			meta, err := LoadSessionMetaWithFS(base, dir, powerLossSessionID)
			if err != nil || meta.Name != "saved" {
				t.Fatalf("saved meta = %q, %v; want the earlier save untouched", meta.Name, err)
			}
		})
	}
}

// A first save that fails leaves no metadata file and no temporary file.
func TestSessionMetaFirstSaveFailureLeavesNoFile(t *testing.T) {
	const dir = "/state"
	sentinel := errors.New("injected fault")
	base := afero.NewMemMapFs()
	err := SaveSessionMetaWithFS(metaFaultFs{Fs: base, renameErr: sentinel}, dir, SessionMeta{ID: powerLossSessionID})
	if !errors.Is(err, sentinel) {
		t.Fatalf("save = %v, want the injected fault", err)
	}
	if names := sessionsDirNames(t, base, dir); len(names) != 0 {
		t.Fatalf("sessions directory = %q, want it empty", names)
	}
}

func TestSessionMetaSaveReportsADirectoryItCannotCreate(t *testing.T) {
	sentinel := errors.New("injected fault")
	base := afero.NewMemMapFs()
	err := SaveSessionMetaWithFS(metaFaultFs{Fs: base, mkdirErr: sentinel}, "/state", SessionMeta{ID: powerLossSessionID})
	if !errors.Is(err, sentinel) {
		t.Fatalf("save = %v, want the injected fault", err)
	}
	if exists, err := afero.Exists(base, SessionsDir("/state")); err != nil || exists {
		t.Fatalf("sessions directory exists = %v, %v; want it never created", exists, err)
	}
}

func TestSessionMetaSaveReportsAnEncodingFailureAndKeepsTheSavedFile(t *testing.T) {
	const dir = "/state"
	base := afero.NewMemMapFs()
	if err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID, Name: "saved"}); err != nil {
		t.Fatal(err)
	}
	namesBefore := sessionsDirNames(t, base, dir)

	sentinel := errors.New("injected fault")
	original := marshalSessionMeta
	marshalSessionMeta = func(any) ([]byte, error) { return nil, sentinel }
	t.Cleanup(func() { marshalSessionMeta = original })

	err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID, Name: "replacement"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("save = %v, want the injected fault", err)
	}
	if names := sessionsDirNames(t, base, dir); !slices.Equal(names, namesBefore) {
		t.Fatalf("sessions directory = %q after the failed save, want %q", names, namesBefore)
	}
	meta, err := LoadSessionMetaWithFS(base, dir, powerLossSessionID)
	if err != nil || meta.Name != "saved" {
		t.Fatalf("saved meta = %q, %v; want the earlier save untouched", meta.Name, err)
	}
}

// A sessions directory that cannot be read is an error, never an empty listing.
func TestListSessionMetasReportsASessionsDirectoryItCannotRead(t *testing.T) {
	const dir = "/state"
	base := afero.NewMemMapFs()
	if err := SaveSessionMetaWithFS(base, dir, SessionMeta{ID: powerLossSessionID}); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("injected fault")
	metas, failures, err := listSessionMetasFSWithErrors(context.Background(), metaFaultFs{Fs: base, openErr: sentinel}, dir)
	if !errors.Is(err, sentinel) {
		t.Fatalf("listing = %v, want the injected fault", err)
	}
	if len(metas) != 0 || len(failures) != 0 {
		t.Fatalf("listing returned metas=%+v failures=%+v with its error", metas, failures)
	}
}
