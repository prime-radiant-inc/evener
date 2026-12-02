package hub

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func requestSessionDocument(t *testing.T, srv *httptest.Server, params appwire.SessionDocumentParams) (appwire.SessionDocumentResponse, error) {
	t.Helper()
	return requestHubMethod[appwire.SessionDocumentResponse](t, srv, appwire.MethodEvenerSessionDocument, params)
}

func requestSessionDocumentChunk(t *testing.T, srv *httptest.Server, params appwire.SessionDocumentChunkParams) (appwire.SessionDocumentChunkResponse, error) {
	t.Helper()
	return requestHubMethod[appwire.SessionDocumentChunkResponse](t, srv, appwire.MethodEvenerSessionDocumentChunk, params)
}

// sessionDocumentServer serves a hub whose one past session works in cwd.
func sessionDocumentServer(t *testing.T, cwd string) *httptest.Server {
	t.Helper()
	past := seedSessionImageSession(t, cwd, sessionImageTestPNG, "image/png")
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
	t.Cleanup(srv.Close)
	return srv
}

// The host-side evener/session/document is the AppWire counterpart of the
// local raw /doc/file read: the same head, total size, revision and
// modification time, from the host's own session folder.
func TestHubSessionDocumentServesTheLocalRead(t *testing.T) {
	cwd := t.TempDir()
	content := []byte("# Plan\n\nStep one.\n")
	modified := time.UnixMilli(1_790_000_000_123)
	writeDocAt(t, filepath.Join(cwd, "plans", "plan.md"), content, modified)
	srv := sessionDocumentServer(t, cwd)

	resp, err := requestSessionDocument(t, srv, appwire.SessionDocumentParams{
		SessionID: sessionImageTestSession,
		Path:      "plans/plan.md",
	})
	if err != nil {
		t.Fatalf("evener/session/document: %v", err)
	}
	if !bytes.Equal(resp.Data, content) || resp.TotalSize != int64(len(content)) {
		t.Fatalf("Data/TotalSize = %q/%d, want the whole file", resp.Data, resp.TotalSize)
	}
	if resp.Revision != docRevisionOf(content) || resp.ModifiedAt != modified.UnixMilli() {
		t.Fatalf("Revision/ModifiedAt = %q/%d, want %q/%d", resp.Revision, resp.ModifiedAt, docRevisionOf(content), modified.UnixMilli())
	}
}

// A file over the cap comes back as its head and its true size, as the local
// route serves it.
func TestHubSessionDocumentSendsTheHeadOfALargeFile(t *testing.T) {
	cwd := t.TempDir()
	content := bytes.Repeat([]byte("a"), docFileMaxBytes+100)
	writeDocAt(t, filepath.Join(cwd, "big.log"), content, time.UnixMilli(1_790_000_000_000))
	srv := sessionDocumentServer(t, cwd)

	resp, err := requestSessionDocument(t, srv, appwire.SessionDocumentParams{SessionID: sessionImageTestSession, Path: "big.log"})
	if err != nil {
		t.Fatalf("evener/session/document: %v", err)
	}
	if len(resp.Data) != docFileMaxBytes || resp.TotalSize != int64(len(content)) || resp.Revision != docRevisionOf(content) {
		t.Fatalf("len(Data)=%d TotalSize=%d Revision=%q, want the %d-byte head of %d and the whole file's revision",
			len(resp.Data), resp.TotalSize, resp.Revision, docFileMaxBytes, len(content))
	}
}

// The method reads only inside the named session's own folder on this hub,
// by the local route's own rule (fspaths.ResolveInRoot): a path that climbs
// out, an absolute path outside the folder, and a symlink that leads out are
// refused as pathOutsideSession; a session this hub does not have, including
// one named on another host, and a missing file are resourceNotFound.
func TestHubSessionDocumentStaysInsideTheSessionFolder(t *testing.T) {
	cwd := docTestRoot(t)
	outside := t.TempDir()
	writeDocAt(t, filepath.Join(outside, "secret.txt"), []byte("secret"), time.UnixMilli(1_790_000_000_000))
	writeDocAt(t, filepath.Join(cwd, "notes.txt"), []byte("notes"), time.UnixMilli(1_790_000_000_000))
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(cwd, "link.txt")); err != nil {
		t.Fatal(err)
	}
	srv := sessionDocumentServer(t, cwd)

	// An absolute path inside the folder is the same file, as on /doc/file.
	inside, err := requestSessionDocument(t, srv, appwire.SessionDocumentParams{SessionID: sessionImageTestSession, Path: filepath.Join(cwd, "notes.txt")})
	if err != nil || string(inside.Data) != "notes" {
		t.Fatalf("absolute path inside the folder = %q, %v; want notes", inside.Data, err)
	}

	for _, tc := range []struct {
		name   string
		params appwire.SessionDocumentParams
		want   appwire.ErrorInfo
	}{
		{"no session", appwire.SessionDocumentParams{Path: "notes.txt"}, appwire.ErrorInvalidParams},
		{"no path", appwire.SessionDocumentParams{SessionID: sessionImageTestSession}, appwire.ErrorInvalidParams},
		{"dot-dot", appwire.SessionDocumentParams{SessionID: sessionImageTestSession, Path: "../" + filepath.Base(outside) + "/secret.txt"}, appwire.ErrorPathOutsideSession},
		{"absolute outside", appwire.SessionDocumentParams{SessionID: sessionImageTestSession, Path: filepath.Join(outside, "secret.txt")}, appwire.ErrorPathOutsideSession},
		{"symlink out", appwire.SessionDocumentParams{SessionID: sessionImageTestSession, Path: "link.txt"}, appwire.ErrorPathOutsideSession},
		{"unknown session", appwire.SessionDocumentParams{SessionID: "01NOPE", Path: "notes.txt"}, appwire.ErrorResourceNotFound},
		{"another host's session", appwire.SessionDocumentParams{SessionID: "h2:" + sessionImageTestSession, Path: "notes.txt"}, appwire.ErrorResourceNotFound},
		{"missing file", appwire.SessionDocumentParams{SessionID: sessionImageTestSession, Path: "gone.txt"}, appwire.ErrorResourceNotFound},
		{"a directory", appwire.SessionDocumentParams{SessionID: sessionImageTestSession, Path: "."}, appwire.ErrorResourceNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := requestSessionDocument(t, srv, tc.params)
			if err == nil {
				t.Fatalf("served %q, want a %s refusal", resp.Data, tc.want)
			}
			if got := sessionImageErrorInfo(t, err); got != string(tc.want) {
				t.Fatalf("refusal = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

// The chunk method serves the host's file as bounded windows of at most
// DocumentDownloadChunkMax, each naming its offset, the true size and one
// version token that holds across the whole file. A zero length is the
// metadata read an explicit download starts with.
func TestHubSessionDocumentChunkServesBoundedWindows(t *testing.T) {
	cwd := t.TempDir()
	content := make([]byte, 2*appwire.DocumentDownloadChunkMax+12345)
	for i := range content {
		content[i] = byte(i*17 + 5)
	}
	modified := time.UnixMilli(1_790_000_000_123)
	writeDocAt(t, filepath.Join(cwd, "big.mp4"), content, modified)
	srv := sessionDocumentServer(t, cwd)

	window := int64(appwire.DocumentDownloadChunkMax)
	version := ""
	for _, tc := range []struct {
		name   string
		offset int64
		length int64
		want   []byte
	}{
		{"first window", 0, window, content[:window]},
		{"second window", window, window, content[window : 2*window]},
		{"tail", 2 * window, window, content[2*window:]},
		{"metadata", 0, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := requestSessionDocumentChunk(t, srv, appwire.SessionDocumentChunkParams{
				SessionID: sessionImageTestSession,
				Path:      "big.mp4",
				Offset:    tc.offset,
				Length:    tc.length,
			})
			if err != nil {
				t.Fatalf("evener/session/documentDownloadChunk: %v", err)
			}
			if !bytes.Equal(resp.Data, tc.want) {
				t.Fatalf("Data = %d bytes, want the %d bytes at offset %d", len(resp.Data), len(tc.want), tc.offset)
			}
			if resp.Offset != tc.offset || resp.TotalSize != int64(len(content)) {
				t.Fatalf("Offset/TotalSize = %d/%d, want %d/%d", resp.Offset, resp.TotalSize, tc.offset, len(content))
			}
			if resp.ModifiedAt != modified.UnixMilli() {
				t.Fatalf("ModifiedAt = %d, want %d", resp.ModifiedAt, modified.UnixMilli())
			}
			if resp.Version == "" {
				t.Fatal("Version is empty; a download cannot detect a changed file without it")
			}
			if version == "" {
				version = resp.Version
			} else if resp.Version != version {
				t.Fatalf("Version = %q, want the file's one version %q", resp.Version, version)
			}
		})
	}
}

// An empty file is a valid document: the metadata read names its zero size and
// a window read answers no bytes without failing.
func TestHubSessionDocumentChunkServesAnEmptyFile(t *testing.T) {
	cwd := t.TempDir()
	writeDocAt(t, filepath.Join(cwd, "empty.mp4"), nil, time.UnixMilli(1_790_000_000_123))
	srv := sessionDocumentServer(t, cwd)

	for _, length := range []int64{0, appwire.DocumentDownloadChunkMax} {
		resp, err := requestSessionDocumentChunk(t, srv, appwire.SessionDocumentChunkParams{
			SessionID: sessionImageTestSession,
			Path:      "empty.mp4",
			Length:    length,
		})
		if err != nil {
			t.Fatalf("length %d: %v", length, err)
		}
		if resp.TotalSize != 0 || len(resp.Data) != 0 || resp.Version == "" {
			t.Fatalf("length %d: TotalSize/Data/Version = %d/%d/%q, want an empty file with a version", length, resp.TotalSize, len(resp.Data), resp.Version)
		}
	}
}

// The chunk request carries its own bounds: a negative or oversized window, an
// offset past the end, an escaping path and a missing file are all refused
// with the same typed errors the whole-document read uses.
func TestHubSessionDocumentChunkRefusesMalformedRequests(t *testing.T) {
	cwd := docTestRoot(t)
	outside := t.TempDir()
	writeDocAt(t, filepath.Join(outside, "secret.txt"), []byte("secret"), time.UnixMilli(1_790_000_000_000))
	writeDocAt(t, filepath.Join(cwd, "notes.txt"), []byte("notes"), time.UnixMilli(1_790_000_000_000))
	srv := sessionDocumentServer(t, cwd)

	for _, tc := range []struct {
		name   string
		params appwire.SessionDocumentChunkParams
		want   appwire.ErrorInfo
	}{
		{"no session", appwire.SessionDocumentChunkParams{Path: "notes.txt"}, appwire.ErrorInvalidParams},
		{"no path", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession}, appwire.ErrorInvalidParams},
		{"negative offset", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession, Path: "notes.txt", Offset: -1}, appwire.ErrorInvalidParams},
		{"negative length", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession, Path: "notes.txt", Length: -1}, appwire.ErrorInvalidParams},
		{"over the window", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession, Path: "notes.txt", Length: appwire.DocumentDownloadChunkMax + 1}, appwire.ErrorInvalidParams},
		{"offset past the end", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession, Path: "notes.txt", Offset: 6, Length: 1}, appwire.ErrorInvalidParams},
		{"dot-dot", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession, Path: "../" + filepath.Base(outside) + "/secret.txt"}, appwire.ErrorPathOutsideSession},
		{"unknown session", appwire.SessionDocumentChunkParams{SessionID: "01NOPE", Path: "notes.txt"}, appwire.ErrorResourceNotFound},
		{"missing file", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession, Path: "gone.txt"}, appwire.ErrorResourceNotFound},
		{"a directory", appwire.SessionDocumentChunkParams{SessionID: sessionImageTestSession, Path: "."}, appwire.ErrorResourceNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := requestSessionDocumentChunk(t, srv, tc.params)
			if err == nil {
				t.Fatalf("served %d bytes, want a %s refusal", len(resp.Data), tc.want)
			}
			if got := sessionImageErrorInfo(t, err); got != string(tc.want) {
				t.Fatalf("refusal = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

// largerFileInfo reports a size larger than the file on disk, so the window
// read that follows the stat runs short exactly as it does when a file shrinks
// between the two.
type largerFileInfo struct {
	os.FileInfo
	size int64
}

func (i largerFileInfo) Size() int64 { return i.size }

// A file that no longer fills the requested window is a changed document, not
// a short chunk: the owner refuses instead of answering fewer bytes than the
// window the controller will validate.
func TestHubSessionDocumentChunkRefusesAShortRead(t *testing.T) {
	cwd := t.TempDir()
	writeDocAt(t, filepath.Join(cwd, "notes.txt"), []byte("notes"), time.UnixMilli(1_790_000_000_000))
	srv := sessionDocumentServer(t, cwd)

	restore := docStat
	docStat = func(f *os.File) (os.FileInfo, error) {
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		return largerFileInfo{FileInfo: info, size: 100}, nil
	}
	t.Cleanup(func() { docStat = restore })

	resp, err := requestSessionDocumentChunk(t, srv, appwire.SessionDocumentChunkParams{
		SessionID: sessionImageTestSession,
		Path:      "notes.txt",
		Length:    10,
	})
	if err == nil {
		t.Fatalf("served %d bytes for a changed file", len(resp.Data))
	}
	if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorConflict) {
		t.Fatalf("refusal = %q (%v), want %q", got, err, appwire.ErrorConflict)
	}
}

// A same-size atomic replacement that preserves the original modification
// time is still a different file version: size and a millisecond mtime cannot
// see it, so a download that trusted them could finish under the version its
// header named.
func TestHubSessionDocumentChunkReportsASameSizeReplacement(t *testing.T) {
	cwd := t.TempDir()
	target := filepath.Join(cwd, "notes.txt")
	modified := time.UnixMilli(1_790_000_000_123)
	writeDocAt(t, target, []byte("aaaa"), modified)
	srv := sessionDocumentServer(t, cwd)

	first, err := requestSessionDocumentChunk(t, srv, appwire.SessionDocumentChunkParams{
		SessionID: sessionImageTestSession,
		Path:      "notes.txt",
		Length:    4,
	})
	if err != nil {
		t.Fatalf("first window: %v", err)
	}
	if string(first.Data) != "aaaa" {
		t.Fatalf("first window = %q, want the original file", first.Data)
	}

	replacement := filepath.Join(cwd, "replacement.txt")
	writeDocAt(t, replacement, []byte("bbbb"), modified)
	if err := os.Rename(replacement, target); err != nil {
		t.Fatal(err)
	}

	second, err := requestSessionDocumentChunk(t, srv, appwire.SessionDocumentChunkParams{
		SessionID: sessionImageTestSession,
		Path:      "notes.txt",
		Length:    4,
	})
	if err != nil {
		t.Fatalf("second window: %v", err)
	}
	if second.Version == first.Version {
		t.Fatalf("a same-size replacement kept version %q", first.Version)
	}
	if string(second.Data) != "bbbb" {
		t.Fatalf("second window = %q, want the replacement file", second.Data)
	}
}

// A rewrite that lands while a window is being read is caught by the restat of
// the same descriptor: the window is refused rather than returned under the
// version read before it.
func TestHubSessionDocumentChunkRefusesAChangeDuringTheRead(t *testing.T) {
	cwd := t.TempDir()
	writeDocAt(t, filepath.Join(cwd, "notes.txt"), []byte("notes"), time.UnixMilli(1_790_000_000_000))
	srv := sessionDocumentServer(t, cwd)

	restore := docStat
	calls := 0
	docStat = func(f *os.File) (os.FileInfo, error) {
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		calls++
		if calls == 2 {
			return largerFileInfo{FileInfo: info, size: 6}, nil
		}
		return info, nil
	}
	t.Cleanup(func() { docStat = restore })

	resp, err := requestSessionDocumentChunk(t, srv, appwire.SessionDocumentChunkParams{
		SessionID: sessionImageTestSession,
		Path:      "notes.txt",
		Length:    5,
	})
	if err == nil {
		t.Fatalf("served %d bytes for a file rewritten during the read", len(resp.Data))
	}
	if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorConflict) {
		t.Fatalf("refusal = %q (%v), want %q", got, err, appwire.ErrorConflict)
	}
}
