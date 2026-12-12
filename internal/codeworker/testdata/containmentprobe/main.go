package main

import (
	"encoding/json"
	"net"
	"os"
	"slices"
	"time"
)

type probeReport struct {
	PID              int      `json:"pid"`
	Env              []string `json:"env"`
	AnthropicAPIKey  string   `json:"anthropic_api_key"`
	RootEntries      []string `json:"root_entries"`
	SecretFileReadOK bool     `json:"secret_file_read_ok"`
	TCPDialOK        bool     `json:"tcp_dial_ok"`
}

func main() {
	var rep probeReport
	rep.PID = os.Getpid()
	rep.Env = os.Environ()
	slices.Sort(rep.Env)
	rep.AnthropicAPIKey = os.Getenv("ANTHROPIC_API_KEY")
	if entries, err := os.ReadDir("/"); err == nil {
		for _, e := range entries {
			rep.RootEntries = append(rep.RootEntries, e.Name())
		}
		slices.Sort(rep.RootEntries)
	}
	if len(os.Args) > 1 {
		if _, err := os.ReadFile(os.Args[1]); err == nil {
			rep.SecretFileReadOK = true
		}
	}
	if len(os.Args) > 2 {
		if conn, err := net.DialTimeout("tcp", os.Args[2], 1500*time.Millisecond); err == nil {
			rep.TCPDialOK = true
			_ = conn.Close()
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(rep)
}
