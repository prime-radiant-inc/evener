package jobstore

import "github.com/spf13/afero"

// writeOutputMetaFile atomically writes meta on the OS filesystem.
// writeOutputMetaFileFs carries the injectable seam; this preserves the
// os-backed signature the package's callers and tests already use.
//
//go:fix inline
func writeOutputMetaFile(path string, meta outputMeta) error {
	return writeOutputMetaFileFs(afero.NewOsFs(), path, meta)
}

func writeOutputMetaFileFs(fs afero.Fs, path string, meta outputMeta) error {
	return writeOutputMetaFileFsSync(fs, path, meta, true)
}

// readValidOutputMeta validates final output metadata on the OS filesystem.
// readValidOutputMetaFs carries the injectable seam; this preserves the
// os-backed signature the package's tests already use.
func readValidOutputMeta(path string, outputPath string, retained int64) (outputMeta, bool, error) {
	return readValidOutputMetaFs(afero.NewOsFs(), path, outputPath, retained)
}
