package htmlapps

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPublishImmutableAndScoped(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(t.TempDir(), "入力.HTML")
	raw := []byte("<p>café</p>\r\n")
	if err := os.WriteFile(src, raw, 0600); err != nil {
		t.Fatal(err)
	}
	open := func(string) (*os.File, error) { return os.Open(src) }
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(root, "wrong"))
	t.Setenv("GIT_CONFIG_COUNT", "bogus")
	const n = 4
	var wg sync.WaitGroup
	ds := make([]Display, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ds[i], errs[i] = Publish(ctx, root, "one", "call", "nested/入力.HTML", open)
		}()
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || ds[i] != ds[0] {
			t.Fatalf("publish %d: %+v %v", i, ds[i], errs[i])
		}
	}
	d := ds[0]
	if d.SizeBytes != len(raw) || d.SnapshotRef == "" {
		t.Fatal(d)
	}
	if _, _, err := Read(ctx, root, "two", d.DisplayID); err == nil {
		t.Fatal("cross-session read")
	}
	second, err := Publish(ctx, root, "two", "call", "nested/入力.HTML", open)
	if err != nil || second.BlobOID != d.BlobOID || second.DisplayID == d.DisplayID {
		t.Fatal(second, err)
	}
	if err = os.Remove(src); err != nil {
		t.Fatal(err)
	}
	replay, err := Publish(ctx, root, "one", "call", d.Path, open)
	if err != nil || replay != d {
		t.Fatal(replay, err)
	}
	got, b, err := Read(ctx, root, "one", d.DisplayID)
	if err != nil || got != d || !bytes.Equal(b, raw) {
		t.Fatal(got, b, err)
	}
}

func TestPublishInputBoundaries(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(t.TempDir(), "f")
	open := func(string) (*os.File, error) { return os.Open(src) }
	for _, path := range []string{"", "../f.html", "d/../f.html", "/f.html", "https://a/f.html", "data:f.html", "a.htm", "bad\x00.html", "\xff.html"} {
		if _, err := Publish(t.Context(), root, "s", "c", path, open); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q: %v", path, err)
		}
	}
	for _, tt := range []struct {
		b   []byte
		err error
	}{{bytes.Repeat([]byte("a"), MaxBytes+1), ErrOversized}, {[]byte{255}, ErrInvalid}, {bytes.Repeat([]byte("a"), MaxBytes), nil}} {
		if err := os.WriteFile(src, tt.b, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Publish(t.Context(), root, "s", "c", "a.html", open)
		if !errors.Is(err, tt.err) {
			t.Fatalf("size %d: %v", len(tt.b), err)
		}
	}
}

func TestMissingBlobNeverRepublishesSource(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(t.TempDir(), "app.html")
	if err := os.WriteFile(src, []byte("blue"), 0600); err != nil {
		t.Fatal(err)
	}
	open := func(string) (*os.File, error) { return os.Open(src) }
	d, err := Publish(t.Context(), root, "s", "call", "app.html", open)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate loss of this test repository's one loose source object. The
	// metadata tree and ref still exist; a retry may not replace the source.
	if err = os.Remove(filepath.Join(root, "html-apps.git", "objects", d.BlobOID[:2], d.BlobOID[2:])); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(src, []byte("pink"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Publish(t.Context(), root, "s", "call", "app.html", open); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	if _, _, err = Read(t.Context(), root, "s", d.DisplayID); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
}
