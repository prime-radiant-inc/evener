package acpinstall

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// extract writes only the pinned archive member. Multiple artifacts never
// replace one another's files.
func extract(archive, bin string, a artifact) error {
	dst := filepath.Join(bin, a.name)
	remaining := int64(maxArtifact)
	save := func(path string, r io.Reader, mode os.FileMode) (err error) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		defer closeOutput(f, &err)
		n, err := io.Copy(f, io.LimitReader(r, remaining+1))
		remaining -= n
		if err != nil {
			return err
		}
		if remaining < 0 {
			return errors.New("extraction limit exceeded")
		}
		return f.Sync()
	}
	if a.format == "zip" {
		z, err := zip.OpenReader(archive)
		if err != nil {
			return err
		}
		defer func() { _ = z.Close() }()
		r, err := z.Open(a.member)
		if err != nil {
			return err
		}
		defer func() { _ = r.Close() }()
		return save(dst, r, 0700)
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if a.format != "tgz" {
		return errors.New("unknown archive format")
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = z.Close() }()
	tr := tar.NewReader(z)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("missing tar member")
		}
		if err != nil {
			return err
		}
		if h.Name == a.member && h.Typeflag == tar.TypeReg {
			return save(dst, tr, 0700)
		}
	}
}
