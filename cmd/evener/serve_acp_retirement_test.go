//go:build unix

package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func acpRetirementRun(t *testing.T) (acpStartRun, *serveRetireClock) {
	t.Helper()
	r := newACPStartRun(t)
	clock := newServeRetireClock()
	r.depsHook = func(deps serveDeps) serveDeps {
		deps.retirementClock = clock
		return deps
	}
	return r, clock
}

func TestACPIdleRetirementResumesVendorConversation(t *testing.T) {
	r, clock := acpRetirementRun(t)
	writeHarnessConfig(t, r.root, r.exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-resumable-peer"})
	fresh, done, stop := r.startRegisteredBySignal(t, "--acp-harness", "fixture", "--daemon-idle-timeout=1h")
	defer stop()
	if d := clock.awaitArm(t); d != time.Hour {
		t.Fatalf("idle deadline: %s", d)
	}
	clock.Advance(time.Hour)
	clock.fire(t)
	awaitACPExit(t, done)
	requireNoHarnessFailure(t, r.state, fresh.SessionID)
	entry, done, stop := r.startRegisteredBySignal(t, "--resume", fresh.SessionID, "--acp-harness", "fixture")
	defer stop()
	client := connectOwner(t, entry)
	row := readOwnerThread(t, client, entry)
	if !row.Evener.Capabilities.Send || row.Evener.HarnessFailure != nil {
		t.Fatal("vendor conversation did not resume")
	}
	identity := appwire.DaemonIdentity{Generation: rendezvous.OwnershipFingerprint(entry)}
	out, err := client.DaemonRetire(t.Context(), appwire.DaemonRetireParams{Identity: identity})
	if err != nil || !out.Accepted {
		t.Fatalf("manual retirement: %+v %v", out, err)
	}
	awaitACPExit(t, done)
}

func TestACPIdleRetirementRequiresArchiveWithoutResume(t *testing.T) {
	root := t.TempDir()
	t.Setenv(envvars.EVENERHubStateRoot.Name, root)
	r, clock := acpRetirementRun(t)
	var savedGeneration atomic.Value
	configure := r.depsHook
	r.depsHook = func(deps serveDeps) serveDeps {
		confirm := deps.confirmArchive
		deps.confirmArchive = func(ctx context.Context, dir, generation string) bool {
			if saved := savedGeneration.Load(); saved != nil {
				return dir == root && generation == saved
			}
			return confirm(ctx, dir, generation)
		}
		return configure(deps)
	}
	r.registerWirePeer(t)
	entry, done, stop := r.startRegisteredBySignal(t, "--acp-harness", "fixture", "--daemon-idle-timeout=1m")
	defer stop()
	client := connectOwner(t, entry)
	status, err := client.DaemonStatus(t.Context(), appwire.DaemonStatusParams{})
	if err != nil {
		t.Fatal(err)
	}
	if status.Lifecycle.TimeoutMillis != 60000 || len(status.Lifecycle.Blockers) == 0 {
		t.Fatalf("unarchived: %+v", status)
	}
	identity := appwire.DaemonIdentity{Generation: rendezvous.OwnershipFingerprint(entry)}
	refused, err := client.DaemonRetire(t.Context(), appwire.DaemonRetireParams{Identity: identity})
	if err != nil || refused.Accepted {
		t.Fatalf("retire: %+v %v", refused, err)
	}
	params := appwire.DaemonIdleTimeoutSetParams{TimeoutMillis: 60000, Archived: true}
	params.Identity.Generation = "stale"
	if _, err := client.DaemonIdleTimeoutSet(t.Context(), params); err == nil {
		t.Fatal("accepted stale ownership")
	}
	params.Identity = identity
	for _, archived := range []bool{true, false} {
		params.Archived = archived
		out, err := client.DaemonIdleTimeoutSet(t.Context(), params)
		if err != nil || (len(out.Lifecycle.Blockers) == 0) != archived {
			t.Fatalf("archived=%t: %+v %v", archived, out, err)
		}
	}
	params.Archived = true
	if _, err := client.DaemonIdleTimeoutSet(t.Context(), params); err != nil {
		t.Fatal(err)
	}
	if d := clock.awaitArm(t); d != time.Minute {
		t.Fatalf("archive deadline: %s", d)
	}
	refused, err = client.DaemonRetire(t.Context(), appwire.DaemonRetireParams{Identity: identity})
	if err == nil && refused.Accepted {
		t.Fatal("lost the vendor conversation without confirming the saved archive decision")
	}
	testwait.Until(t, "manual refusal restores idle deadline", func() bool {
		status, err := client.DaemonStatus(t.Context(), appwire.DaemonStatusParams{})
		return err == nil && status.Lifecycle.Deadline != ""
	})
	clock.Advance(time.Minute)
	clock.fire(t)
	testwait.Until(t, "automatic refusal restores idle deadline", func() bool {
		status, err := client.DaemonStatus(t.Context(), appwire.DaemonStatusParams{})
		return err == nil && status.Lifecycle.LastAttempt != nil && status.Lifecycle.LastAttempt.Error != "" && status.Lifecycle.Deadline != ""
	})
	if row := readOwnerThread(t, client, entry); !row.Evener.Capabilities.Send {
		t.Fatal("conversation unavailable after failed archive confirmation")
	}
	savedGeneration.Store(identity.Generation)
	clock.Advance(time.Minute)
	clock.fire(t)
	awaitACPExit(t, done)
	reopened, done, stop := r.startRegistered(t, "--resume", entry.SessionID, "--acp-harness", "fixture")
	defer stopWorker(t, done, stop)
	row := readOwnerThread(t, connectOwner(t, reopened), reopened)
	if row.Evener.Capabilities.Send || row.Evener.HarnessFailure == nil {
		t.Fatal("expected history-only access")
	}
}

func awaitACPExit(t *testing.T, done <-chan error) {
	t.Helper()
	if err := testwait.Receive(t, "idle worker exit", done); err != nil {
		t.Fatal(err)
	}
}

func TestACPIdleRetirementProtectsActivePrompt(t *testing.T) {
	p := newInputPeer(t)
	if _, err := p.start("start-a", "hold:a"); err != nil {
		t.Fatal(err)
	}
	p.awaitPrompts("hold:a")
	status, err := p.client.DaemonStatus(p.ctx, appwire.DaemonStatusParams{})
	if err != nil || status.Lifecycle.EligibleSince != "" {
		t.Fatalf("idle clock during prompt: %+v %v", status, err)
	}
	identity := appwire.DaemonIdentity{Generation: rendezvous.OwnershipFingerprint(p.entry)}
	if _, err := p.client.DaemonIdleTimeoutSet(p.ctx, appwire.DaemonIdleTimeoutSetParams{Identity: identity, Archived: true}); err != nil {
		t.Fatal(err)
	}
	out, err := p.client.DaemonRetire(p.ctx, appwire.DaemonRetireParams{Identity: identity})
	if err != nil || out.Accepted || len(out.Lifecycle.Blockers) == 0 || out.Lifecycle.Blockers[0].Category != "turn" {
		t.Fatalf("during prompt: %+v %v", out, err)
	}
	p.release("a")
	p.awaitIdle()
}
