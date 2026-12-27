package launchconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// LoadLayer reads a Layer from path. A missing file is not an error —
// it returns a zero Layer.
func LoadLayer(path string) (Layer, error) {
	return loadLayerFS(afero.NewOsFs(), path)
}

// loadLayerFS is the filesystem seam beneath LoadLayer: it reads a Layer over
// an injected afero.Fs. Production passes afero.NewOsFs(), whose calls forward
// straight to the os package, so behavior is identical to a direct os.ReadFile;
// tests and fuzzers inject an in-memory or sandboxed filesystem.
func loadLayerFS(fs afero.Fs, path string) (Layer, error) {
	data, err := afero.ReadFile(fs, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Layer{}, nil
		}
		return Layer{}, fmt.Errorf("launchconfig: read %s: %w", path, err)
	}
	return parseLayer(path, data)
}

// parseLayer decodes data, naming path in a failure.
func parseLayer(path string, data []byte) (Layer, error) {
	var out Layer
	if _, err := tomlDecode(data, &out); err != nil {
		return Layer{}, fmt.Errorf("launchconfig: parse %s: %w", path, err)
	}
	return out, nil
}

// readProjectFile reads a file a checkout supplies, refusing devices, pipes and
// oversized files.
func readProjectFile(fs afero.Fs, path string) ([]byte, error) {
	return execenv.ReadFileCappedFS(fs, path)
}

// decodeProjectFile decodes a launch config file a checkout supplies. It refuses
// a key spelled in two different cases: the decoder treats them as one setting
// and picks either value, so a reader could not tell what they are approving.
func decodeProjectFile(data []byte) (Layer, toml.MetaData, error) {
	var out Layer
	metadata, err := tomlDecode(data, &out)
	if err != nil {
		return Layer{}, metadata, err
	}
	spellings := map[string]string{}
	for _, key := range metadata.Keys() {
		if len(key) > 1 && strings.EqualFold(key[0], "env") {
			continue // environment variable names are case-sensitive
		}
		name := key.String()
		if other, seen := spellings[strings.ToLower(name)]; seen && other != name {
			return Layer{}, metadata, fmt.Errorf("%s and %s are the same setting; keep one", other, name)
		}
		spellings[strings.ToLower(name)] = name
	}
	return out, metadata, nil
}

// SaveLayer writes a Layer to path durably and atomically (fsatomic.Write).
// Mode 0600.
func SaveLayer(path string, layer Layer) error {
	return writeAtomic(path, func(w io.Writer) error { return writeLayer(w, layer) })
}

// SaveLocalLayer writes the project's launch.local.toml and records its content
// as approved: a layer the user saved through Evener is the user's own. Because
// LoadProjectLayer omits an unapproved launch.local.toml from the editor,
// replacing the file without review would clobber unreviewed hand-edits on disk
// while merging into it would bless unreviewed checkout settings, so saving
// refuses with ErrUnreviewed until the file is approved or deleted.
func SaveLocalLayer(paths Paths, cwd string, layer Layer, now time.Time) error {
	if paths.Meta == "" {
		return errNoApprovalRecord
	}
	if status, _, _ := loadLocalFileFS(afero.NewOsFs(), paths); status.Trust != TrustAbsent && status.Trust != TrustTrusted {
		return ErrUnreviewed
	}
	// The hash comes from what is being saved, never from the file: something else
	// may write there in the meantime.
	var encoded bytes.Buffer
	if err := writeLayer(&encoded, layer); err != nil {
		return fmt.Errorf("launchconfig: encode %s: %w", paths.ProjectFile, err)
	}
	hash, err := CanonicalHashTOML(encoded.Bytes())
	if err != nil {
		return err
	}
	if err := SaveLayer(paths.ProjectFile, layer); err != nil {
		return err
	}
	return UpdateMeta(paths.Meta, cwd, now, func(m *Meta) { m.LocalTrust = m.LocalTrust.Approve(hash, now) })
}

// UpdateMeta applies change to the project's record at path, creating the record
// when there is none. An unreadable record is replaced: its approvals already
// count for nothing, and keeping it would leave no way to approve anything again.
func UpdateMeta(path, cwd string, now time.Time, change func(*Meta)) error {
	meta, err := LoadMeta(path)
	if err != nil || meta.Schema == 0 {
		meta = Meta{Schema: 1, CWD: cwd, CreatedAt: now}
	}
	change(&meta)
	return SaveMeta(path, meta)
}

func writeAtomic(path string, encode func(io.Writer) error) error {
	if err := fsatomic.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("launchconfig: mkdir %s: %w", filepath.Dir(path), err)
	}
	var buf bytes.Buffer
	if err := encode(&buf); err != nil {
		return fmt.Errorf("launchconfig: encode %s: %w", path, err)
	}
	if err := fsatomic.Write(path, buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("launchconfig: write %s: %w", path, err)
	}
	return nil
}

// LoadMeta reads a Meta from path. Missing returns a zero value.
func LoadMeta(path string) (Meta, error) {
	return loadMetaFS(afero.NewOsFs(), path)
}

// loadMetaFS is the filesystem seam beneath LoadMeta. See loadLayerFS.
func loadMetaFS(fs afero.Fs, path string) (Meta, error) {
	data, err := afero.ReadFile(fs, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Meta{}, nil
		}
		return Meta{}, fmt.Errorf("launchconfig: read %s: %w", path, err)
	}
	var out Meta
	if _, err := toml.Decode(string(data), &out); err != nil {
		return Meta{}, fmt.Errorf("launchconfig: parse %s: %w", path, err)
	}
	return out, nil
}

// tomlDecode is the inverse of SaveLayer's encoder; exposed for use by
// callers (the resolver) that have already read raw bytes.
func tomlDecode(data []byte, out any) (toml.MetaData, error) {
	return toml.Decode(string(data), out)
}

// SaveMeta writes a Meta to path durably and atomically. Mode 0600.
func SaveMeta(path string, meta Meta) error {
	return writeAtomic(path, func(w io.Writer) error {
		return toml.NewEncoder(w).Encode(meta)
	})
}
