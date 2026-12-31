// Command evener-transcript-v2-upgrade converts selected legacy transcript v1
// files into the semantic-only transcript v2 format.
package transcriptv2upgrade

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
)

const legacyFormatVersion = 1

// transcriptReadBufferBytes is the scan buffer both transcript passes read
// through, matching the repo's other transcript readers: one underlying read
// per 64 KiB instead of bufio's 4 KiB default.
const transcriptReadBufferBytes = 64 * 1024

// Sentinels for the ways a transcript can fail inspection or conversion, so
// callers can tell them apart without reading the message.
var (
	errEmptyTranscript          = errors.New("empty transcript")
	errIncompleteHeader         = errors.New("incomplete transcript header")
	errIncompleteFinalRecord    = errors.New("incomplete final record")
	errNotTranscriptHeader      = errors.New("not a transcript header")
	errNotLegacyHeader          = errors.New("require transcript header with format_version")
	errUnsupportedFormatVersion = errors.New("unsupported transcript format_version")
	errUnsupportedRecordKind    = errors.New("unsupported record kind")
	errBackupExists             = errors.New("backup already exists")
)

type options struct {
	root   string
	cutoff time.Time
	apply  bool
}

type summary struct {
	candidates      int
	eligible        int
	upgraded        int
	skippedCurrent  int
	skippedOld      int
	removedAPICalls int
	errors          int
}

type preparedTranscript struct {
	path            string
	data            []byte
	original        os.FileInfo
	sourceDigest    []byte
	removedAPICalls int
}

// transcriptFile is the transcript inspectTranscriptHeader and
// prepareTranscript read: io.ReadCloser plus the Stat their size and mtime
// checks need.
type transcriptFile interface {
	io.ReadCloser
	Stat() (os.FileInfo, error)
}

// openTranscriptFile opens a transcript for reading; a test swaps it to
// observe the reads a pass issues. Production never assigns it.
var openTranscriptFile = func(path string) (transcriptFile, error) {
	history, err := transcript.OpenHistoryFile(identifier.OpenRegularNoFollow(path))
	if errors.Is(err, transcript.ErrUnsupportedFormat) {
		// Let the legacy decoder diagnose empty and malformed JSONL.
		return identifier.OpenRegularNoFollow(path)
	}
	return history, err
}

func Run(args []string, _ io.Reader, stdout, stderr io.Writer) int {
	return run(args, time.Now(), stdout, stderr)
}

func run(args []string, now time.Time, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("evener transcript-v2-upgrade", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", "", "projects root containing */sessions/*.transcript.jsonl (required)")
	since := flags.Duration("since", 120*time.Hour, "upgrade v1 transcripts modified within this rolling window")
	apply := flags.Bool("apply", false, "replace eligible transcripts and retain .v1.bak backups")
	flags.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: evener-transcript-v2-upgrade --root <projects-root> [--since 120h] [--apply]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "evener-transcript-v2-upgrade: positional arguments are not accepted")
		return 2
	}
	if strings.TrimSpace(*root) == "" {
		_, _ = fmt.Fprintln(stderr, "evener-transcript-v2-upgrade: --root is required")
		return 2
	}
	if *since <= 0 {
		_, _ = fmt.Fprintln(stderr, "evener-transcript-v2-upgrade: --since must be positive")
		return 2
	}

	result, failures, err := upgradeRoot(options{
		root:   *root,
		cutoff: now.Add(-*since),
		apply:  *apply,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "evener-transcript-v2-upgrade: %v\n", err)
		return 1
	}
	for _, failure := range failures {
		_, _ = fmt.Fprintf(stderr, "evener-transcript-v2-upgrade: %v\n", failure)
	}
	_, _ = fmt.Fprintf(stdout,
		"candidates=%d eligible=%d upgraded=%d skipped_current=%d skipped_old=%d removed_api_calls=%d errors=%d\n",
		result.candidates,
		result.eligible,
		result.upgraded,
		result.skippedCurrent,
		result.skippedOld,
		result.removedAPICalls,
		result.errors,
	)
	if result.errors != 0 {
		return 1
	}
	return 0
}

func upgradeRoot(opts options) (summary, []error, error) {
	paths, err := discoverTranscripts(opts.root)
	if err != nil {
		return summary{}, nil, err
	}

	result := summary{candidates: len(paths)}
	var failures []error
	for _, path := range paths {
		version, info, err := inspectTranscriptHeader(path)
		if err != nil {
			result.errors++
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if version == transcript.FormatVersion {
			result.skippedCurrent++
			continue
		}
		if version != legacyFormatVersion {
			result.errors++
			failures = append(failures, fmt.Errorf("%s: %w %d", path, errUnsupportedFormatVersion, version))
			continue
		}
		if info.ModTime().Before(opts.cutoff) {
			result.skippedOld++
			continue
		}

		result.eligible++
		if err := requireUnusedBackup(path); err != nil {
			result.errors++
			failures = append(failures, err)
			continue
		}
		prepared, err := prepareTranscript(path)
		if err != nil {
			result.errors++
			failures = append(failures, err)
			continue
		}
		result.removedAPICalls += prepared.removedAPICalls
		if !opts.apply {
			continue
		}
		if err := replaceTranscript(prepared); err != nil {
			result.errors++
			failures = append(failures, err)
			continue
		}
		result.upgraded++
	}
	return result, failures, nil
}

func discoverTranscripts(root string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Base(filepath.Dir(path)) != "sessions" || !strings.HasSuffix(entry.Name(), ".transcript.jsonl") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("discover transcripts below %s: %w", root, err)
	}
	slices.Sort(paths)
	return paths, nil
}

func inspectTranscriptHeader(path string) (int, os.FileInfo, error) {
	file, err := openTranscriptFile(path)
	if err != nil {
		return 0, nil, fmt.Errorf("open: %w", err)
	}
	defer file.Close() //nolint:errcheck
	info, err := file.Stat()
	if err != nil {
		return 0, nil, fmt.Errorf("stat: %w", err)
	}
	line, complete, bytesRead, err := transcript.ReadLine(bufio.NewReaderSize(file, transcriptReadBufferBytes), transcript.DefaultMaxLineBytes)
	if err != nil {
		return 0, nil, fmt.Errorf("record 1: %w", err)
	}
	if !complete {
		if bytesRead == 0 {
			return 0, nil, errEmptyTranscript
		}
		return 0, nil, fmt.Errorf("record 1: %w", errIncompleteHeader)
	}
	var boundary struct {
		Kind          string `json:"kind"`
		FormatVersion int    `json:"format_version"`
	}
	if err := json.Unmarshal(line, &boundary); err != nil {
		return 0, nil, fmt.Errorf("record 1: decode transcript header boundary: %w", err)
	}
	if boundary.Kind != "header" {
		return 0, nil, fmt.Errorf("record 1: kind %q is %w", boundary.Kind, errNotTranscriptHeader)
	}
	if boundary.FormatVersion == transcript.FormatVersion {
		if _, err := transcript.DecodeHeader(line); err != nil {
			return 0, nil, fmt.Errorf("record 1: %w", err)
		}
	}
	return boundary.FormatVersion, info, nil
}

func prepareTranscript(path string) (preparedTranscript, error) {
	file, err := openTranscriptFile(path)
	if err != nil {
		return preparedTranscript{}, fmt.Errorf("%s: open: %w", path, err)
	}
	defer file.Close() //nolint:errcheck
	info, err := file.Stat()
	if err != nil {
		return preparedTranscript{}, fmt.Errorf("%s: stat: %w", path, err)
	}
	source := sha256.New()
	reader := bufio.NewReaderSize(io.TeeReader(file, source), transcriptReadBufferBytes)

	headerLine, complete, bytesRead, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
	if err != nil {
		return preparedTranscript{}, fmt.Errorf("%s: record 1: %w", path, err)
	}
	if !complete {
		if bytesRead == 0 {
			return preparedTranscript{}, fmt.Errorf("%s: %w", path, errEmptyTranscript)
		}
		return preparedTranscript{}, fmt.Errorf("%s: record 1: %w", path, errIncompleteHeader)
	}
	convertedHeader, err := convertHeader(headerLine)
	if err != nil {
		return preparedTranscript{}, fmt.Errorf("%s: record 1: %w", path, err)
	}

	var output bytes.Buffer
	output.Write(convertedHeader)
	output.WriteByte('\n')
	nextSeq := 0
	removedAPICalls := 0
	for recordNumber := 2; ; recordNumber++ {
		line, complete, bytesRead, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil {
			return preparedTranscript{}, fmt.Errorf("%s: record %d: %w", path, recordNumber, err)
		}
		if !complete {
			if bytesRead == 0 {
				break
			}
			return preparedTranscript{}, fmt.Errorf("%s: record %d: %w", path, recordNumber, errIncompleteFinalRecord)
		}

		var boundary struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(line, &boundary); err != nil {
			return preparedTranscript{}, fmt.Errorf("%s: record %d: decode record boundary: %w", path, recordNumber, err)
		}
		switch boundary.Kind {
		case "entry":
			entry, err := transcript.DecodeEntry(line)
			if err != nil {
				return preparedTranscript{}, fmt.Errorf("%s: record %d: %w", path, recordNumber, err)
			}
			entry.Seq = nextSeq
			converted, err := json.Marshal(entry)
			if err != nil {
				return preparedTranscript{}, fmt.Errorf("%s: record %d: encode entry: %w", path, recordNumber, err)
			}
			if _, err := transcript.DecodeEntry(converted); err != nil {
				return preparedTranscript{}, fmt.Errorf("%s: record %d: validate converted entry: %w", path, recordNumber, err)
			}
			output.Write(converted)
			output.WriteByte('\n')
			nextSeq++
		case "api_call":
			removedAPICalls++
		default:
			return preparedTranscript{}, fmt.Errorf("%s: record %d: %w %q", path, recordNumber, errUnsupportedRecordKind, boundary.Kind)
		}
	}

	return preparedTranscript{
		path:            path,
		data:            output.Bytes(),
		original:        info,
		sourceDigest:    source.Sum(nil),
		removedAPICalls: removedAPICalls,
	}, nil
}

func convertHeader(line []byte) ([]byte, error) {
	var boundary struct {
		Kind          string `json:"kind"`
		FormatVersion int    `json:"format_version"`
	}
	if err := json.Unmarshal(line, &boundary); err != nil {
		return nil, fmt.Errorf("decode transcript header boundary: %w", err)
	}
	if boundary.Kind != "header" || boundary.FormatVersion != legacyFormatVersion {
		return nil, fmt.Errorf("%w %d", errNotLegacyHeader, legacyFormatVersion)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		return nil, fmt.Errorf("decode transcript header: %w", err)
	}
	version, err := json.Marshal(transcript.FormatVersion)
	if err != nil {
		return nil, fmt.Errorf("encode transcript format version: %w", err)
	}
	fields["format_version"] = version
	converted, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode transcript header: %w", err)
	}
	if _, err := transcript.DecodeHeader(converted); err != nil {
		return nil, fmt.Errorf("validate converted transcript header: %w", err)
	}
	return converted, nil
}

// Process-cut tests interrupt publication after the backup exists.
var beforeTranscriptRename func(temporaryPath string)

func replaceTranscript(prepared preparedTranscript) (err error) {
	if err := requireUnusedBackup(prepared.path); err != nil {
		return err
	}
	source, err := identifier.OpenRegularNoFollow(prepared.path)
	if err != nil {
		return fmt.Errorf("%s: reopen v1 transcript: %w", prepared.path, err)
	}
	defer source.Close() //nolint:errcheck
	temporary, err := os.CreateTemp(filepath.Dir(prepared.path), ".evener-transcript-v2-*")
	if err != nil {
		return fmt.Errorf("%s: create temporary transcript: %w", prepared.path, err)
	}
	defer func() {
		if err != nil {
			opened, _ := temporary.Stat()
			named, _ := os.Lstat(temporary.Name())
			if os.SameFile(opened, named) {
				err = errors.Join(err, os.Remove(temporary.Name()))
			}
		}
		err = errors.Join(err, temporary.Close())
	}()

	if _, err := temporary.Write(prepared.data); err != nil {
		return fmt.Errorf("%s: write temporary transcript: %w", prepared.path, err)
	}
	if err := transcript.CopyReplacementMetadata(source, temporary, prepared.original); err != nil {
		return fmt.Errorf("%s: preserve transcript metadata: %w", prepared.path, err)
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("%s: sync temporary transcript: %w", prepared.path, err)
	}
	if err := publishTranscript(prepared, source, temporary); err != nil {
		return fmt.Errorf("%s: publish v2 transcript: %w", prepared.path, err)
	}
	return nil
}

func publishTranscript(prepared preparedTranscript, source, temporary *os.File) error {
	stage, err := temporary.Stat()
	if err != nil {
		return err
	}
	dir := filepath.Dir(prepared.path)
	state := filepath.Dir(dir)
	id := strings.TrimSuffix(filepath.Base(prepared.path), schema.SessionTranscriptSuffix)
	release, err := schema.TryPublishTranscript(state, id)
	if err != nil {
		return err
	}
	defer release()
	unguard, err := transcript.GuardRemoval(prepared.path)
	if err != nil {
		return err
	}
	defer unguard()
	// Check all v1 bytes, including records omitted from the v2 file. Size
	// and mtime alone cannot distinguish an in-place rewrite.
	digest := sha256.New()
	if _, err := io.Copy(digest, io.NewSectionReader(source, 0, prepared.original.Size())); err != nil {
		return err
	}
	if !bytes.Equal(digest.Sum(nil), prepared.sourceDigest) {
		return errors.New("transcript changed during conversion")
	}
	checkSource := func(expected os.FileInfo) error {
		if deleted, err := schema.SessionMetaTombstoned(state, id); err != nil {
			return err
		} else if deleted {
			return schema.ErrSessionDeleted
		}
		return checkGeneration(prepared.path, expected)
	}
	if err := checkSource(prepared.original); err != nil {
		return err
	}

	// Link never overwrites a backup. Both names refer to the complete v1
	// until one atomic rename replaces the canonical path.
	backupPath := prepared.path + ".v1.bak"
	if err := os.Link(prepared.path, backupPath); err != nil {
		return fmt.Errorf("create v1 backup: %w", err)
	}
	linked, err := source.Stat() // Linking changes ctime.
	if err != nil {
		return err
	}
	if err := source.Sync(); err != nil {
		return err
	}
	if err := fsatomic.SyncDir(dir); err != nil {
		return err
	}
	if beforeTranscriptRename != nil {
		beforeTranscriptRename(temporary.Name())
	}
	if err := checkGeneration(temporary.Name(), stage); err != nil {
		return err
	}
	if err := checkGeneration(backupPath, linked); err != nil {
		return err
	}
	if err := checkSource(linked); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), prepared.path); err != nil {
		return err
	}
	if err := fsatomic.SyncDir(dir); err != nil {
		return fmt.Errorf("%w: %w", fsatomic.ErrPublished, err)
	}
	return nil
}

func checkGeneration(path string, opened os.FileInfo) error {
	named, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(opened, named) || opened.Mode() != named.Mode() || opened.Size() != named.Size() || !opened.ModTime().Equal(named.ModTime()) ||
		apptranscript.FileChangeIdentity(opened) != apptranscript.FileChangeIdentity(named) {
		return fmt.Errorf("%s changed during conversion", path)
	}
	return nil
}

func requireUnusedBackup(path string) error {
	backupPath := path + ".v1.bak"
	_, err := os.Lstat(backupPath)
	switch {
	case err == nil:
		return fmt.Errorf("%s: %w", backupPath, errBackupExists)
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("%s: inspect backup: %w", backupPath, err)
	}
}
