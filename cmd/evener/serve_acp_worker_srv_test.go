package main

import (
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/server"
)

// TestACPWorkerEmitReadsInstalledServerSafely pins the synchronization between
// the server pointer a worker's MCP surface reads from its HTTP goroutines and
// the serve path that installs it: the surface serves calls before the serve
// path finishes setup, so the emit read and the install write are genuinely
// concurrent and must not touch one bare field.
func TestACPWorkerEmitReadsInstalledServerSafely(t *testing.T) {
	w := &acpWorker{id: "srv-install-race"}
	srv := server.NewServer(server.ServerConfig{})
	defer srv.Close()

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for range 200 {
			w.emit(events.New(events.NotesUpdatedData{HumanNote: "whiteboard"}))
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for range 200 {
			w.srv.Store(srv)
			w.srv.Store(nil)
		}
	}()
	close(start)
	wg.Wait()
}
