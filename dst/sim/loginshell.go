//go:build dst

package sim

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"primeradiant.com/evener/dst/kernel"
)

// loginShell runs what somebody asks for through ssh. It is a small POSIX
// shell: lists, if, while, case, quoting, the parameter expansions and the few
// commands that a controller sends to a host. A command it lacks is a fault of
// the simulator, not an answer.
func (w *World) loginShell(p *kernel.Proc) int {
	if len(p.Argv) != 3 || p.Argv[1] != "-c" {
		w.fault("harness", "the login shell cannot run "+strings.Join(p.Argv, " "))
		return 2
	}
	s := &script{w: w, words: shellTokens(p.Argv[2]), vars: map[string]string{}}
	run := s.list()
	if s.bad == "" && len(s.words) > 0 {
		s.bad = "leftover " + s.words[0].text
	}
	if s.bad != "" {
		w.fault("harness", fmt.Sprintf("the login shell cannot read %q: %s", p.Argv[2], s.bad))
		return 2
	}
	s.alone = s.commands == 1
	status := run()
	if s.done {
		return s.status
	}
	return status
}

type shellToken struct {
	text string // as written, with its quotes
	op   bool   // an operator, a redirection or a line end
}

// script is a parsed command line and the state of its run.
type script struct {
	w        *World
	words    []shellToken
	bad      string
	commands int
	alone    bool // the whole line is one command, which takes the shell's place
	behind   bool // the command runs in the background
	vars     map[string]string
	done     bool // exit was called
	status   int
}

func shellTokens(text string) []shellToken {
	var out []shellToken
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == ' ' || c == '\t':
			i++
		case strings.IndexByte(";&|\n()", c) >= 0:
			n := 1
			if i+1 < len(text) && text[i+1] == c && c != '\n' && c != '(' && c != ')' {
				n = 2
			}
			out = append(out, shellToken{text[i : i+n], true})
			i += n
		default:
			from := i
			for i < len(text) && strings.IndexByte(" \t;&|\n()", text[i]) < 0 {
				switch text[i] {
				case '\'':
					i += 1 + max(strings.IndexByte(text[i+1:], '\''), 0)
				case '"':
					for i++; i < len(text) && text[i] != '"'; i++ {
						if text[i] == '\\' {
							i++
						}
					}
				case '\\':
					i++
				case '>', '<':
					if i+1 < len(text) && text[i+1] == '&' {
						i++
					}
				}
				i++
			}
			word := text[from:min(i, len(text))]
			out = append(out, shellToken{word, strings.IndexAny(strings.TrimLeft(word, "0123456789"), "<>") == 0})
		}
	}
	return out
}

func (s *script) at(texts ...string) bool {
	return len(s.words) > 0 && slices.Contains(texts, s.words[0].text)
}

func (s *script) take(text string) bool {
	if !s.at(text) {
		return false
	}
	s.words = s.words[1:]
	return true
}

func (s *script) want(text string) {
	if !s.take(text) && s.bad == "" {
		s.bad = "no " + text
	}
}

// list reads commands up to one of the words that end it.
func (s *script) list(stop ...string) func() int {
	var all []func() int
	for s.bad == "" {
		for s.take(";") || s.take("\n") {
		}
		if len(s.words) == 0 || s.at(stop...) {
			break
		}
		c := s.chain()
		if s.take("&") {
			inFront := c
			c = func() int {
				s.behind = true
				defer func() { s.behind = false }()
				return inFront()
			}
		}
		all = append(all, c)
	}
	return func() (status int) {
		for _, c := range all {
			if s.done {
				break
			}
			status = c()
		}
		return status
	}
}

// chain reads commands joined by && and ||.
func (s *script) chain() func() int {
	left := s.command()
	for s.bad == "" && s.at("&&", "||") {
		first, wantZero := left, s.words[0].text == "&&"
		s.words = s.words[1:]
		second := s.command()
		left = func() int {
			status := first()
			if !s.done && (status == 0) == wantZero {
				return second()
			}
			return status
		}
	}
	return left
}

func (s *script) command() func() int {
	s.commands++
	switch {
	case s.take("if"):
		cond := s.list("then")
		s.want("then")
		yes, no := s.list("else", "fi"), func() int { return 0 }
		if s.take("else") {
			no = s.list("fi")
		}
		s.want("fi")
		return func() int {
			if cond() == 0 && !s.done {
				return yes()
			}
			return no()
		}
	case s.take("while"):
		cond := s.list("do")
		s.want("do")
		body := s.list("done")
		s.want("done")
		return func() (status int) {
			for !s.done && cond() == 0 {
				status = body()
			}
			return status
		}
	case s.take("case"):
		return s.choice()
	}
	return s.simple()
}

func (s *script) choice() func() int {
	if len(s.words) == 0 {
		s.bad = "nothing after case"
		return nil
	}
	word := s.words[0].text
	s.words = s.words[1:]
	s.want("in")
	type arm struct {
		pattern string
		body    func() int
	}
	var arms []arm
	for s.bad == "" {
		for s.take("\n") {
		}
		if s.take("esac") {
			break
		}
		if len(s.words) == 0 {
			s.bad = "no esac"
			break
		}
		pattern := s.words[0].text
		s.words = s.words[1:]
		s.want(")")
		arms = append(arms, arm{pattern, s.list(";;", "esac")})
		s.take(";;")
	}
	return func() int {
		text := s.expand(word, false)
		for _, a := range arms {
			if matches(s.expand(a.pattern, true), text) {
				return a.body()
			}
		}
		return 0
	}
}

func (s *script) simple() func() int {
	var words, redirects []string
	for len(s.words) > 0 && (!s.words[0].op || strings.ContainsAny(s.words[0].text, "<>")) {
		if s.words[0].op {
			redirects = append(redirects, s.words[0].text)
		} else {
			words = append(words, s.words[0].text)
		}
		s.words = s.words[1:]
	}
	if len(words) == 0 {
		s.bad = "a command is missing"
		return nil
	}
	return func() int {
		if name, value, ok := strings.Cut(words[0], "="); ok && len(words) == 1 && !strings.ContainsAny(name, `'"$/`) {
			s.vars[name] = s.expand(value, false)
			return 0
		}
		var args []string
		for _, x := range words {
			args = append(args, s.expand(x, false))
		}
		files, opened, err := s.redirect(redirects)
		defer func() {
			for _, f := range opened {
				_ = f.Close()
			}
		}()
		if err != nil {
			fmt.Fprintln(os.Stderr, "sh:", err)
			return 1
		}
		return s.run(args, files, len(redirects) > 0)
	}
}

func (s *script) redirect(list []string) (files [3]*os.File, opened []*os.File, err error) {
	files = [3]*os.File{os.Stdin, os.Stdout, os.Stderr}
	for _, x := range list {
		at := strings.IndexAny(x, "<>")
		fd := map[byte]int{'<': 0, '>': 1}[x[at]]
		if at > 0 {
			fd, _ = strconv.Atoi(x[:at])
		}
		to := x[at+1:]
		if n, ok := strings.CutPrefix(to, "&"); ok {
			from, _ := strconv.Atoi(n)
			files[fd] = files[from]
			continue
		}
		how := os.O_RDONLY
		if x[at] == '>' {
			how = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		}
		f, err := os.OpenFile(s.expand(to, false), how, 0o666)
		if err != nil {
			return files, opened, err
		}
		opened, files[fd] = append(opened, f), f
	}
	return files, opened, nil
}

func (s *script) run(args []string, files [3]*os.File, redirected bool) int {
	out := files[1]
	switch args[0] {
	case ":", "true":
		return 0
	case "false":
		return 1
	case "exit":
		s.done = true
		if len(args) > 1 {
			s.status, _ = strconv.Atoi(args[1])
		}
		return s.status
	case "test", "[":
		return s.test(args)
	case "echo":
		fmt.Fprintln(out, strings.Join(args[1:], " "))
		return 0
	case "printf":
		return s.printf(out, args[1:])
	case "uname":
		if len(args) == 2 && (args[1] == "-s" || args[1] == "-m") {
			fmt.Fprintln(out, map[string]string{"-s": "Linux", "-m": "x86_64"}[args[1]])
			return 0
		}
	case "id":
		if len(args) == 2 && args[1] == "-u" {
			fmt.Fprintln(out, os.Getuid())
			return 0
		}
	case "command":
		if len(args) == 3 && args[1] == "-v" {
			found, err := exec.LookPath(args[2])
			if err != nil {
				return 127
			}
			fmt.Fprintln(out, found)
			return 0
		}
	case "nohup":
		return s.run(args[1:], files, true)
	default:
		if s.w.Asks != nil {
			args = s.w.Asks(args)
		}
		return s.program(args, files, redirected)
	}
	s.w.fault("harness", "the login shell cannot run "+strings.Join(args, " "))
	return 2
}

func (s *script) test(args []string) int {
	if args[0] == "[" {
		args = args[:len(args)-1]
	}
	if len(args) != 3 {
		s.w.fault("harness", "the login shell cannot test "+strings.Join(args[1:], " "))
		return 2
	}
	holds, x := false, args[2]
	switch args[1] {
	case "-n":
		holds = x != ""
	case "-z":
		holds = x == ""
	case "-L":
		st, err := os.Lstat(x)
		holds = err == nil && st.Mode()&os.ModeSymlink != 0
	default:
		st, err := os.Stat(x)
		holds = err == nil && (args[1] == "-e" || args[1] == "-d" && st.IsDir() || args[1] == "-f" && st.Mode().IsRegular() || args[1] == "-x" && st.Mode()&0o111 != 0)
	}
	if holds {
		return 0
	}
	return 1
}

// printf knows %s and backslash escapes, and uses the format again while
// arguments are left.
func (s *script) printf(out io.Writer, args []string) int {
	format, args := strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\\`, `\`).Replace(args[0]), args[1:]
	var b strings.Builder
	for {
		parts := strings.Split(format, "%s")
		for i, x := range parts {
			b.WriteString(x)
			if i+1 < len(parts) && len(args) > 0 {
				b.WriteString(args[0])
				args = args[1:]
			}
		}
		if len(args) == 0 || len(parts) == 1 {
			break
		}
	}
	_, _ = io.WriteString(out, b.String())
	return 0
}

// program runs an executable file.
func (s *script) program(args []string, files [3]*os.File, redirected bool) int {
	name, err := exec.LookPath(args[0])
	if err != nil {
		if !strings.Contains(args[0], "/") && args[0] != "evener" {
			s.w.fault("harness", "the login shell lacks "+args[0])
		}
		fmt.Fprintf(files[2], "sh: 1: %s: not found\n", args[0])
		return 127
	}
	if s.alone && !redirected && !s.behind {
		err := syscall.Exec(name, args, os.Environ())
		fmt.Fprintf(files[2], "sh: 1: %s: %v\n", args[0], err)
		return 126
	}
	child, err := os.StartProcess(name, args, &os.ProcAttr{Files: files[:], Env: os.Environ()})
	if err != nil {
		fmt.Fprintf(files[2], "sh: 1: %s: %v\n", args[0], err)
		return 126
	}
	if s.behind {
		_ = child.Release()
		return 0
	}
	st, err := child.Wait()
	if err != nil {
		return 127
	}
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return st.ExitCode()
}

// expand removes the quotes of a word and fills in its parameters. In a
// pattern, quoted characters stand for themselves.
func (s *script) expand(word string, pattern bool) string {
	var b strings.Builder
	put := func(text string, quoted bool) {
		if pattern && quoted {
			text = strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(text)
		}
		b.WriteString(text)
	}
	inside := false // double quotes
	for i := 0; i < len(word); i++ {
		switch c := word[i]; {
		case c == '"':
			inside = !inside
		case c == '\'' && !inside:
			n := strings.IndexByte(word[i+1:], '\'')
			put(word[i+1:i+1+max(n, 0)], true)
			i += n + 1
		case c == '\\' && i+1 < len(word):
			i++
			put(word[i:i+1], true)
		case c == '$' && i+1 < len(word):
			n, value := s.parameter(word[i+1:])
			if n == 0 {
				put("$", inside)
				continue
			}
			put(value, inside)
			i += n
		default:
			put(word[i:i+1], inside)
		}
	}
	return b.String()
}

// parameter reads what follows a dollar sign. It returns how long it is.
func (s *script) parameter(text string) (int, string) {
	get := func(name string) string {
		if v, ok := s.vars[name]; ok {
			return v
		}
		return os.Getenv(name)
	}
	if text[0] == '{' {
		end := strings.IndexByte(text, '}')
		body := text[1:max(end, 1)]
		at := strings.IndexAny(body, "-:%")
		if at < 0 {
			return end + 1, get(body)
		}
		value, rest := get(body[:at]), body[at:]
		switch {
		case rest == "%/*":
			if slash := strings.LastIndexByte(value, '/'); slash >= 0 {
				value = value[:slash]
			}
		case rest[0] == '%':
			s.w.fault("harness", "the login shell cannot expand ${"+body+"}")
		case value == "":
			value = strings.TrimPrefix(strings.TrimPrefix(rest, ":"), "-")
		}
		return end + 1, value
	}
	n := 0
	for n < len(text) && (text[n] == '_' || text[n] >= 'a' && text[n] <= 'z' || text[n] >= 'A' && text[n] <= 'Z' || n > 0 && text[n] >= '0' && text[n] <= '9') {
		n++
	}
	return n, get(text[:n])
}

// matches compares a text with a shell pattern, whose * also covers slashes.
func matches(pattern, text string) bool {
	const slash = "\x01"
	ok, err := path.Match(strings.ReplaceAll(pattern, "/", slash), strings.ReplaceAll(text, "/", slash))
	return ok && err == nil
}
