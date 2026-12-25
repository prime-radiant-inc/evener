//go:build dst

package sim

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// Execution is one run of a marked command.
type Execution struct {
	Mark  string `json:"mark"`
	At    int64  `json:"at"`
	Ended bool   `json:"ended"`
	Until int64  `json:"until"`
}

// shell is the machine's sh and bash. It knows the few commands the scripted
// model uses and refuses everything else like a real shell would.
func (w *World) shell(p *kernel.Proc) int {
	text := ""
	for i := 1; i < len(p.Argv); i++ {
		if strings.HasPrefix(p.Argv[i], "-") && strings.HasSuffix(p.Argv[i], "c") && i+1 < len(p.Argv) {
			text = p.Argv[i+1]
			break
		}
	}
	signal.Ignore(syscall.SIGPIPE)
	status := 0
	var ran *Execution
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == ';' || r == '\n' }) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		status = 0
		switch f[0] {
		case "mark":
			ran = &Execution{Mark: f[1], At: w.Now().Microseconds()}
			w.Ran = append(w.Ran, ran)
			w.K.Trace.Note(p.Label, "ran", f[1])
		case "sleep":
			s, _ := strconv.ParseFloat(f[1], 64)
			time.Sleep(time.Duration(s * float64(time.Second)))
		case "echo", "printf":
			fmt.Println(strings.Join(f[1:], " "))
		case "fill":
			n, _ := strconv.Atoi(f[1])
			for ; n > 0; n -= 80 {
				fmt.Println(filler(min(n, 80) - 1))
			}
		case "env":
			for _, e := range os.Environ() {
				fmt.Println(e)
			}
		case "true", ":", "set", "export", "cd":
		case "false":
			status = 1
		case "exit":
			status, _ = strconv.Atoi(f[1])
			return status
		default:
			fmt.Fprintf(os.Stderr, "%s: %s: command not found\n", filepath.Base(p.Exe), f[0])
			status = 127
		}
	}
	if ran != nil {
		ran.Ended, ran.Until = true, w.Now().Microseconds()
	}
	return status
}
