//go:build evenerfuzz

package acpbridge

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// FuzzACPJournalOwnership checks that only the matching thread and saved
// harness can recover the active receipt by its exact mutation ID.
func FuzzACPJournalOwnership(f *testing.F) {
	f.Add("send-1", uint8(0))
	f.Add(" 雪/\"\\\n", uint8(1))
	f.Add("\x00", uint8(255))
	f.Fuzz(func(t *testing.T, mutationID string, owner uint8) {
		if mutationID == "" || len(mutationID) > 256 || !utf8.ValidString(mutationID) {
			t.Skip() // Keep the fixture bounded and its nonempty key representable in JSON.
		}
		root := t.TempDir()
		profile := fmt.Sprintf("acp-%d", owner)
		meta := schema.SessionMeta{ID: "thread", ProfileID: profile, ACPHarness: profile, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work"}}
		if err := schema.SaveSessionMeta(root, meta); err != nil {
			t.Fatal(err)
		}
		dir := schema.SessionWorkDir(root, meta.ID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		turnID := "t_" + identifier.EncodeUUID([16]byte{6: 0x70, 8: 0x80, 15: owner})
		want := Receipt{Method: appwire.MethodTurnStart, TurnID: turnID, Status: statusDispatching}
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte("4:ping")))
		saved := Store{journalPath: filepath.Join(dir, "acp.json"), disk: journal{
			ThreadID: meta.ID, Profile: profile, CWD: meta.EnvInfo.WorkingDir, Active: mutationID,
			Receipts: map[string]*admission{mutationID: {Receipt: want, Digest: digest}},
		}}
		if err := saved.save(); err != nil {
			t.Fatal(err)
		}

		j, err := readJournal(root, saved.journalPath, meta.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := (&Store{disk: j}).Lookup(mutationID); !ok || got != want || j.Active != mutationID {
			t.Fatalf("mutation %q: active=%q receipt=%+v found=%t, want %+v", mutationID, j.Active, got, ok, want)
		}
		if _, err := readJournal(root, saved.journalPath, "other-thread"); err == nil {
			t.Fatal("another thread claimed the journal")
		}
		meta.ACPHarness = profile + "-other"
		if err := schema.SaveSessionMeta(root, meta); err != nil {
			t.Fatal(err)
		}
		if _, err := readJournal(root, saved.journalPath, meta.ID); err == nil {
			t.Fatal("another harness claimed the journal")
		}
	})
}
