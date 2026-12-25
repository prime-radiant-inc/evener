package schema

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/afero"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// damagedFileSuffix names a damaged record kept beside the one that replaced
// it; further distinct ones carry a number after it.
const damagedFileSuffix = ".damaged"

// KeepDamagedFile copies the damaged file at path beside it, with the time it
// was written, before a save replaces it. The damaged file itself stays in
// place until then, so an interrupted repair leaves the record damaged rather
// than absent. Contents already kept are not copied again.
func KeepDamagedFile(fs afero.Fs, path string) error {
	data, err := readMetaFile(fs, path)
	if err != nil {
		return fmt.Errorf("read damaged file: %w", err)
	}
	kept := path + damagedFileSuffix
	for n := 2; ; n++ {
		earlier, err := readMetaFile(fs, kept)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return fmt.Errorf("read kept file: %w", err)
		}
		if bytes.Equal(earlier, data) {
			return nil
		}
		kept = fmt.Sprintf("%s%s-%d", path, damagedFileSuffix, n)
	}
	if err := fsatomic.WriteFS(fs, kept, data, 0o600); err != nil {
		return fmt.Errorf("keep damaged file: %w", err)
	}
	if info, err := fs.Stat(path); err == nil {
		_ = fs.Chtimes(kept, info.ModTime(), info.ModTime())
	}
	return nil
}
