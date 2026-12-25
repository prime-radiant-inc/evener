package reach

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// treeFile is one file of a git tree: its git mode and the id of its content.
type treeFile struct{ mode, blob string }

// Tree is the content of one git tree. The rules read trees, never a
// checkout, so a merge candidate nobody has checked out is planned the same
// way as HEAD, and an uncommitted file cannot change an answer.
type Tree struct {
	rev   string
	files map[string]treeFile
	// paths are the files' slash-separated paths in byte order.
	paths []string
	// readBlobs calls each once for every blob id, in order.
	readBlobs func(ids []string, each func(id string, data []byte) error) error
}

func newTree(rev string, files map[string]treeFile, readBlobs func([]string, func(string, []byte) error) error) *Tree {
	return &Tree{rev: rev, files: files, paths: slices.Sorted(maps.Keys(files)), readBlobs: readBlobs}
}

// ReadTree lists the tree of rev, a commit or a tree, in repo.
func ReadTree(repo, rev string) (*Tree, error) {
	entries, err := GitPaths(repo, "ls-tree", "-r", "-z", "--full-tree", "--end-of-options", rev)
	if err != nil {
		return nil, err
	}
	files := make(map[string]treeFile, len(entries))
	for _, entry := range entries {
		// Each entry is "<mode> <type> <id>\t<path>".
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("git ls-tree printed %q", entry)
		}
		files[name] = treeFile{mode: fields[0], blob: fields[2]}
	}
	return newTree(rev, files, func(ids []string, each func(string, []byte) error) error {
		return catBlobs(repo, ids, each)
	}), nil
}

// GitPaths runs a git command in repo that lists NUL-separated paths.
func GitPaths(repo string, args ...string) ([]string, error) {
	out, err := git(repo, args...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for p := range strings.SplitSeq(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// git runs git in dir and returns its standard output.
func git(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// catBlobs streams blobs through one git cat-file process.
func catBlobs(repo string, ids []string, each func(id string, data []byte) error) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	cmd.Dir = repo
	cmd.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := func() error {
		out := bufio.NewReaderSize(stdout, 1<<20)
		for _, id := range ids {
			// "<id> blob <size>\n<content>\n", or "<id> missing\n".
			header, err := out.ReadString('\n')
			if err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			fields := strings.Fields(header)
			if len(fields) != 3 || fields[0] != id || fields[1] != "blob" {
				return fmt.Errorf("git cat-file printed %q for blob %s", strings.TrimSpace(header), id)
			}
			size, err := strconv.Atoi(fields[2])
			if err != nil {
				return err
			}
			data := make([]byte, size+1)
			if _, err := io.ReadFull(out, data); err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			if err := each(id, data[:size]); err != nil {
				return err
			}
		}
		return nil
	}()
	if readErr != nil {
		cancel()
		_ = cmd.Wait()
		return readErr
	}
	return cmd.Wait()
}

// ReadFile returns one file's content.
func (t *Tree) ReadFile(name string) ([]byte, error) {
	file, ok := t.files[name]
	if !ok {
		return nil, fmt.Errorf("%s: no such file in %s", name, t.rev)
	}
	var content []byte
	err := t.readBlobs([]string{file.blob}, func(_ string, data []byte) error {
		content = data
		return nil
	})
	return content, err
}

// sourceFacts is what the rules read from one source file.
type sourceFacts struct {
	Imports []string
	// Names are the strings that could name a path.
	Names []string
	// GoEndings are the ends of the paths of the Go files that TypeScript
	// source names.
	GoEndings []string
	// Embeds are the patterns of the file's //go:embed lines.
	Embeds []string
	// Walks reports a call that walks a directory tree.
	Walks bool
	// ListsFiles and AsksTopLevel report strings that ask git for the
	// tracked files and for the root of the checkout.
	ListsFiles, AsksTopLevel bool
}

// A sourceReader reads the facts of one kind of source file.
type sourceReader func(data []byte) (sourceFacts, error)

// facts reads the named files, by name, parsing on every core.
func (t *Tree) facts(read sourceReader, names []string) (map[string]sourceFacts, error) {
	blobs := make([]string, 0, len(names))
	namesOf := map[string][]string{}
	for _, name := range names {
		blob := t.files[name].blob
		if namesOf[blob] == nil {
			blobs = append(blobs, blob)
		}
		namesOf[blob] = append(namesOf[blob], name)
	}
	type source struct {
		blob string
		data []byte
	}
	sources := make(chan source)
	found := make(map[string]sourceFacts, len(names))
	var mu sync.Mutex
	var errs []error
	var workers sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		workers.Go(func() {
			for s := range sources {
				facts, err := read(s.data)
				mu.Lock()
				for _, name := range namesOf[s.blob] {
					if err != nil {
						errs = append(errs, fmt.Errorf("%s: %w", name, err))
					}
					found[name] = facts
				}
				mu.Unlock()
			}
		})
	}
	err := t.readBlobs(blobs, func(blob string, data []byte) error {
		sources <- source{blob, data}
		return nil
	})
	close(sources)
	workers.Wait()
	return found, errors.Join(append(errs, err)...)
}
