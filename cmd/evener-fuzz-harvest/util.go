package fuzzharvest

import (
	"bufio"
	"io"
	"os"
)

// jsonlMaxLineBytes bounds one harvested line. It is wide enough for a long
// recorded line (a big SSE stream, a large frame); a wider line ends that
// file's harvest, which costs the corpus seeds and nothing else.
const jsonlMaxLineBytes = 128 << 20

// forEachJSONLine calls fn with each non-empty line of a JSONL file. The line
// slice is only valid for the duration of the call (it is reused). A file open
// or scan error is returned; fn itself drops malformed lines, so it has no error
// to propagate.
func forEachJSONLine(path string, fn func(line []byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck
	return scanJSONLines(f, fn)
}

func scanJSONLines(f io.Reader, fn func(line []byte)) error {
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), jsonlMaxLineBytes)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		fn(line)
	}
	return sc.Err()
}
