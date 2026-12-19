package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"

	"golang.org/x/term"
)

// errMCPInputMissing reports that stdin ended before a requested line was
// supplied.
var errMCPInputMissing = errors.New("input line was not provided")

// mcpStdin reads line-oriented login input. A terminal stdin reads client
// lines one byte at a time without readahead and reads secrets or authorization
// redirects through term.ReadPassword without echo; a piped stdin shares one
// buffer across all reads so sequential piped lines are never lost.
type mcpStdin struct {
	terminal *os.File
	buffered *bufio.Reader
}

func newMCPStdin(stdin io.Reader) *mcpStdin {
	if file, ok := stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		return &mcpStdin{terminal: file}
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	return &mcpStdin{buffered: bufio.NewReader(stdin)}
}

func (s *mcpStdin) isTerminal() bool {
	return s != nil && s.terminal != nil
}

// readVisibleLine reads one non-secret line, prompting on promptOut only for a
// terminal. The returned line has its trailing line ending removed.
func (s *mcpStdin) readVisibleLine(prompt string, promptOut io.Writer) (string, error) {
	if s.isTerminal() && promptOut != nil && prompt != "" {
		if _, err := io.WriteString(promptOut, prompt); err != nil {
			return "", err
		}
		flushMCPWriter(promptOut)
	}
	return s.readLine()
}

// readSecret reads one hidden line for a client secret or authorization
// redirect URL. A terminal disables echo with term.ReadPassword; a pipe reads
// one line from the shared buffer. The input is never echoed or logged.
func (s *mcpStdin) readSecret(prompt string, promptOut io.Writer) (string, error) {
	if !s.isTerminal() {
		return s.bufferedLine()
	}
	if promptOut != nil && prompt != "" {
		if _, err := io.WriteString(promptOut, prompt); err != nil {
			return "", err
		}
		flushMCPWriter(promptOut)
	}
	value, err := readMCPHiddenLine(int(s.terminal.Fd()))
	if promptOut != nil {
		_, _ = io.WriteString(promptOut, "\n")
		flushMCPWriter(promptOut)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", errMCPInputMissing
		}
		return "", err
	}
	return string(value), nil
}

// readMCPHiddenLine reads one hidden terminal line. term.ReadPassword restores
// the terminal only on a normal return, so an interrupt while echo is disabled
// restores the saved state before exiting.
func readMCPHiddenLine(fd int) ([]byte, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return term.ReadPassword(fd)
	}
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case sig := <-interrupts:
			_ = term.Restore(fd, state)
			os.Exit(exitCodeForSignal(sig))
		case <-done:
		}
	})
	value, readErr := term.ReadPassword(fd)
	close(done)
	signal.Stop(interrupts)
	wg.Wait()
	return value, readErr
}

func (s *mcpStdin) readLine() (string, error) {
	if s.isTerminal() {
		return readMCPTerminalLine(s.terminal)
	}
	return s.bufferedLine()
}

func (s *mcpStdin) bufferedLine() (string, error) {
	line, err := s.buffered.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				return "", errMCPInputMissing
			}
			return line, nil
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// readMCPTerminalLine reads one line byte by byte so no input typed for a
// later prompt sits in a read-ahead buffer when ReadPassword runs.
func readMCPTerminalLine(file *os.File) (string, error) {
	var line []byte
	var one [1]byte
	for {
		n, err := file.Read(one[:])
		if n > 0 {
			if one[0] == '\n' {
				return strings.TrimSuffix(string(line), "\r"), nil
			}
			line = append(line, one[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(line) == 0 {
					return "", errMCPInputMissing
				}
				return strings.TrimSuffix(string(line), "\r"), nil
			}
			return "", err
		}
	}
}

func mcpInputError(err error, message string) error {
	if errors.Is(err, errMCPInputMissing) || errors.Is(err, io.EOF) {
		return errors.New(message)
	}
	return fmt.Errorf("reading input: %w", err)
}
