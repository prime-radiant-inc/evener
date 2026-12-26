//go:build !windows

package mergeq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testwait"
)

// writeExecutable writes an executable script, holding syscall.ForkLock so a
// concurrent fork in this test binary cannot inherit the write descriptor and
// fail its own exec with ETXTBSY. execsupport/orphanpipe/orphanpipetest's
// WriteScript and install_test.go's writeExecutable hold it for the same reason.
func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// pidGone reports whether pid has terminated. A zombie counts: the process is
// dead, and its parent may not have reaped it yet.
func pidGone(pid int) bool {
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return true
	}
	trimmed := strings.TrimSpace(string(state))
	return trimmed == "" || strings.HasPrefix(trimmed, "Z")
}

// TestGHCancellationKillsTheRealCLIAChildWrapperLeaves pins that a cancelled
// call stops the request, not just the wait. WaitDelay bounds the captured pipes
// but kills nothing, so a `gh` that is a wrapper starting the real CLI without
// `exec` would leave the CLI running after the wrapper died, and the helper
// would report 130 for a wait whose enqueue was still in flight.
//
// The staging is the production shape: the wrapper backgrounds a child that
// ignores SIGTERM and then exits, exactly as a wrapper that does not `exec`
// does. The child publishes its pid, the context is cancelled, and the child
// must be gone. A pipe bound alone cannot pass this: closing the pipe returns
// from Run, it does not stop the child.
func TestGHCancellationKillsTheRealCLIAChildWrapperLeaves(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// The child ignores TERM, so only a group KILL reaches it, and it holds no
	// pipe: this case must fail on the child's survival alone.
	child := filepath.Join(dir, "child.sh")
	// Both paths are quoted: t.TempDir() can sit under a TMPDIR with a space in
	// it, and an unquoted one would make the redirect or the exec a syntax error,
	// so no pid would be published and the case would time out before it could
	// cancel anything.
	writeExecutable(t, child, `#!/usr/bin/env bash
trap '' TERM
printf '%s\n' "$$" > `+shellquote.Literal(pidFile)+`
while :; do sleep 0.05; done
`)
	wrapper := filepath.Join(dir, "gh")
	// No exec: the wrapper starts the child and exits, handing nothing on.
	writeExecutable(t, wrapper, `#!/usr/bin/env bash
`+shellquote.Literal(child)+` &
sleep 0.2
exit 0
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// An explicit handle. Empty reads EVENER_MERGEQ_GH_GROUP_FILE, and an
	// inherited value would make this fixture publish over, and then clear, a
	// live launcher's handle for the helper it is stopping.
	groupFile := filepath.Join(t.TempDir(), "gh-group")
	done := make(chan error, 1)
	go func() {
		_, err := (GHClient{GH: wrapper, GroupFile: groupFile}).run(ctx, "api", "graphql")
		done <- err
	}()
	var childPID int
	testwait.Until(t, "the wrapper's child to publish its pid", func() bool {
		body, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(string(body)))
		if err != nil {
			return false
		}
		childPID = parsed
		return true
	})
	// Registered once the pid is known and before any assertion can abort, so a
	// failed check stops the child instead of leaving it to PID 1 -- a case that
	// checks for a leak must not leak.
	t.Cleanup(func() {
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after cancellation")
	}
	testwait.Until(t, fmt.Sprintf("the wrapper's client child %d to be killed", childPID), func() bool {
		return pidGone(childPID)
	})
}

// TestGHKilledWhileWaitingForItsReplyIsNotARefusal pins the three endings a
// GitHub call can have: killed while waiting, a refusal, and a body-less
// transport failure.
//
// A gh wrapper prints a diagnostic to stderr -- a progress note, a warning about
// the gh version -- and is then killed while it is still waiting for the reply,
// because the enqueue deadline expired. GitHub may have accepted the mutation
// before the kill. If stderr alone were treated as the refusal, the client would
// report a definite rejection, Execute would skip the read that finds out, and the
// operator would be told the enqueue failed for a pull request that is queued.
//
// What separates a refusal from an unknown ending is that the process reached its
// OWN exit status. This case distinguishes them by killing the wrapper with
// SIGKILL from inside itself -- an exit status is impossible, exactly as it is
// when the deadline kills the group -- after writing the diagnostic.
func TestGHKilledWhileWaitingForItsReplyIsNotARefusal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	killed := filepath.Join(dir, "gh-killed")
	// A token this test chose, so the check below pins that the reader is handed
	// whatever gh wrote to stderr rather than that any wording survived.
	const killDetail = "fixture-kill-detail-4f7c"
	// SIGKILL, not TERM: this is the ending the enqueue deadline produces (the
	// client cancels with a group KILL), and it is the one with no exit status.
	// The diagnostic goes to stderr first, so a client that reads stderr alone
	// calls this a refusal.
	writeExecutable(t, killed, `#!/usr/bin/env bash
printf '%s\n' `+shellquote.Literal("gh: "+killDetail)+` >&2
kill -9 "$$"
`)
	c := GHClient{GH: killed, GroupFile: filepath.Join(dir, "group")}
	_, err := c.run(context.Background(), "api", "graphql")
	if err == nil {
		t.Fatal("a killed call was read as success: nothing answered it")
	}
	var refusal *RefusalError
	if errors.As(err, &refusal) {
		t.Fatalf("error = %v, reported as a refusal: the process never reached an exit status, so its outcome is unknown and an enqueue that GitHub accepted must still be reconciled", err)
	}
	// The diagnostic is still carried, so the operator keeps what gh said. The
	// opaque token is this fixture's own, so a pass means stderr crossed the
	// classification rather than that the detail happened to be reused.
	if !strings.Contains(err.Error(), killDetail) {
		t.Fatalf("error = %v, want the stderr this fixture emitted (%s) carried as detail: the diagnostic is context a reader needs and is not what makes this a refusal", err, killDetail)
	}

	// And a call that DID run to its own exit and answered is still a refusal, with
	// the same stderr: the classification is the reply, and stderr only carries it.
	rejected := filepath.Join(dir, "gh-rejected")
	writeExecutable(t, rejected, `#!/usr/bin/env bash
printf '%s' '{"data":{"enqueuePullRequest":null},"errors":[{"type":"UNPROCESSABLE","message":"protected branch"}]}'
printf 'gh: could not enqueue: protected branch\n' >&2
exit 1
`)
	c = GHClient{GH: rejected, GroupFile: filepath.Join(dir, "group")}
	_, err = c.run(context.Background(), "api", "graphql")
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a RefusalError: the process exited 1 on its own, so its answer is no and reconciling it would report another operator's entry as this invocation's work", err)
	}

	// And a call that reached its own exit WITHOUT a reply body is not a refusal,
	// whatever it wrote to stderr. That is a transport failure: GitHub may have
	// performed the mutation before the connection broke. `gh` answers a rejected
	// GraphQL request with the response body on stdout, so the body -- not the exit
	// status and not the diagnostic -- is what says GitHub declined.
	transport := filepath.Join(dir, "gh-transport")
	// Another opaque token, for the same reason: what is being pinned is that
	// the transport's own words reach the reader.
	const transportDetail = "fixture-transport-detail-93ab"
	writeExecutable(t, transport, `#!/usr/bin/env bash
printf '%s\n' `+shellquote.Literal("gh: Post https://api.github.com/graphql: read tcp: "+transportDetail)+` >&2
exit 1
`)
	c = GHClient{GH: transport, GroupFile: filepath.Join(dir, "group")}
	_, err = c.run(context.Background(), "api", "graphql")
	if err == nil {
		t.Fatal("a failed call with no reply was read as success")
	}
	if errors.As(err, &refusal) {
		t.Fatalf("error = %v, reported as a refusal: the call exited 1 but GitHub's reply never arrived, so whether the mutation landed is unknown and the run must read the queue back", err)
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("error = %v, want ErrOutcomeUnknown: a body-less failure is an unknown outcome, and calling it a failure is what reported an accepted enqueue as refused", err)
	}
	if !strings.Contains(err.Error(), transportDetail) {
		t.Fatalf("error = %v, want the diagnostic this fixture emitted (%s) carried: the operator needs to read what the transport said", err, transportDetail)
	}

	// The refusal direction: a rejected GraphQL request answers with a body on
	// stdout. That is the only ending where the answer is a definite no.
	deferred := filepath.Join(dir, "gh-graphql-refused")
	writeExecutable(t, deferred, `#!/usr/bin/env bash
printf '%s' '{"data":{"enqueuePullRequest":null},"errors":[{"type":"UNPROCESSABLE","message":"Pull request is not mergeable"}]}'
printf 'gh: Pull request is not mergeable\n' >&2
exit 1
`)
	c = GHClient{GH: deferred, GroupFile: filepath.Join(dir, "group")}
	_, err = c.run(context.Background(), "api", "graphql")
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a RefusalError: GitHub answered the request and the answer was no, which is an answer and not something to reconcile", err)
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("error = %v, also reads as unknown: a refused request has an answer", err)
	}
}

// TestGHPublishDoesNotRemoveAHandleItNeverWrote pins that the client only removes
// a handle it published.
//
// The handle path is configuration -- EVENER_MERGEQ_GH_GROUP_FILE or
// GroupFile -- and a caller can point it anywhere. Publication renames a fresh
// file over that name; when the rename fails, whatever was at the name is not
// this client's and must survive the call.
func TestGHPublishDoesNotRemoveAHandleItNeverWrote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// A directory at the handle name: the rename onto it fails, which is the
	// publication failure this case needs. It is also the thing a careless cleanup
	// deletes, because os.Remove removes an empty directory.
	handle := filepath.Join(dir, "gh-group")
	if err := os.Mkdir(handle, 0o700); err != nil {
		t.Fatalf("make a directory at the handle name: %v", err)
	}
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, "#!/usr/bin/env bash\nprintf '{\"data\":{}}'\n")
	c := GHClient{GH: gh, GroupFile: handle}
	if _, err := c.run(context.Background(), "api", "graphql"); err != nil {
		t.Fatalf("run: %v, want the call to succeed: a handle that cannot be published costs the launcher a fallback and must not fail a GitHub call", err)
	}
	info, err := os.Lstat(handle)
	if err != nil {
		t.Fatalf("the configured handle name is gone: %v -- the client removed something it never wrote, and a caller that pointed it at an existing directory lost it", err)
	}
	if !info.IsDir() {
		t.Fatalf("the name is now %v, want the directory the caller had there left untouched", info.Mode())
	}
}

// TestGHDrainWithoutAReplyIsNotSuccess pins the rule the drain bound cannot
// state by itself. orphanpipe reads ErrWaitDelay after a zero exit as success,
// because normally the child answered and only a descendant kept the pipe open.
// A gh wrapper that backgrounds the real CLI and returns exits before writing
// anything, and that case must not read as a reply: Enqueue would report a
// mutation that never landed. Both scripts exit 0 and leave a descendant
// holding the pipe; only the one that wrote a whole reply is a success.
func TestGHDrainWithoutAReplyIsNotSuccess(t *testing.T) {
	t.Parallel()
	// Both scripts exit 0 and leave a descendant holding the pipe. The first
	// writes nothing before it goes; the second writes a whole reply first and
	// then leaves the same kind of descendant behind. Only the first is a
	// missing answer, and the drain bound must tell them apart.
	silent := filepath.Join(t.TempDir(), "gh-silent")
	writeExecutable(t, silent, "#!/usr/bin/env bash\n( sleep 30 ) &\nexit 0\n")
	answered := filepath.Join(t.TempDir(), "gh-answered")
	writeExecutable(t, answered, "#!/usr/bin/env bash\nprintf '{\"data\":{\"repository\":{\"pullRequest\":{\"id\":\"PR_1\",\"state\":\"OPEN\"}}}}'\n( sleep 30 ) &\nexit 0\n")

	c := GHClient{GH: silent, GroupFile: filepath.Join(t.TempDir(), "group")}
	out, err := c.run(context.Background(), "api", "graphql")
	if err == nil {
		t.Fatalf("a wrapper that exited before answering was read as a successful call (out %q): an enqueue would be reported as landed on a reply nobody received", string(out))
	}
	if !errors.Is(err, ErrIncompleteReply) {
		t.Fatalf("error = %v, want ErrIncompleteReply", err)
	}

	// And the case the drain bound exists for still succeeds: a complete reply,
	// with a descendant merely holding the pipe open.
	c = GHClient{GH: answered, GroupFile: filepath.Join(t.TempDir(), "group")}
	out, err = c.run(context.Background(), "api", "graphql")
	if err != nil {
		t.Fatalf("a complete reply with a descendant holding the pipe was refused: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("the complete reply was discarded")
	}
}

// TestGraphqlRefusalWantsRejectionEvidenceNotAMessage pins what makes a reply a
// definitive refusal.
//
// A refusal is GitHub saying no to the REQUEST, and it says that in the entry's
// own shape: a `type` (UNPROCESSABLE, FORBIDDEN, NOT_FOUND) and no `path`.
//
// What is not a refusal is a field-resolution error -- an entry carrying a
// `path`, which means GitHub executed the mutation and then failed while
// building the reply. The write may already have landed, so classifying that as
// the answer skips the read that would find the PR queued and reports an enqueue
// GitHub performed as failed. Nor is an entry with no `type` and no `path`: it
// is an execution failure that says nothing structured about the request.
func TestGraphqlRefusalWantsRejectionEvidenceNotAMessage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		body      string
		want      bool
		rationale string
	}{
		{
			name: "a request-level rejection is a refusal",
			body: `{"data":{"enqueuePullRequest":null},"errors":[{"type":"UNPROCESSABLE","message":"protected branch"}]}`,
			want: true,
		},
		{
			name: "another request-level type is a refusal too",
			body: `{"data":{"enqueuePullRequest":null},"errors":[{"type":"FORBIDDEN","message":"not authorized to jump the queue"}]}`,
			want: true,
		},
		{
			name: "a field-resolution error is not",
			body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":3}}},"errors":[{"type":"INTERNAL","path":["enqueuePullRequest"],"message":"something went wrong"}]}`,
			want: false,
		},
		{
			name: "an untyped execution failure is not",
			body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":3}}},"errors":[{"message":"internal error"}]}`,
			want: false,
		},
		{
			name: "a whole body with no errors is not",
			body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":3}}}}`,
			want: false,
		},
		{
			name: "an empty errors array is not",
			body: `{"data":{"enqueuePullRequest":null},"errors":[]}`,
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg, got := graphqlRefusal([]byte(tc.body))
			if got != tc.want {
				t.Fatalf("graphqlRefusal(%s) = %q, %v, want a refusal of %v: reading this the other way either skips the read-back for a write that may have landed or spends one on a request GitHub declined", tc.body, msg, got, tc.want)
			}
		})
	}
}

// TestGHGatewayBodyIsNotAnAnswerToTheMutation pins that a whole JSON body on a
// non-zero exit is not, by itself, GitHub's answer.
//
// The three endings are refused, succeeded and unknown, and only GitHub's reply
// separates them. A reply is not the same thing as a body: `gh` prints whatever
// it received on stdout, and a gateway in front of the API answers a failed
// request with its own JSON diagnostic -- `{"message":"Server Error","status":
// "502"}` -- which is valid JSON with no `errors` array, so it is neither cut
// off nor a refusal.
//
// The exit status is not an observation about the queue, the 502 establishes
// nothing about whether GitHub applied the mutation, so the outcome stays
// unknown and the run reads the queue back.
//
// Driven through Execute with a real gh on PATH, because the classification is
// only worth anything if the run acts on it: the enqueue's gateway error has to
// reach the read-back and let it decide.
func TestGHGatewayBodyIsNotAnAnswerToTheMutation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// A token this test chose, so the detail check below pins that gh's stderr
	// survives the classification rather than that production wording does. The
	// literal cannot appear in production copy, so it cannot stand in for one.
	const detail = "fixture-gateway-detail-8c41"
	// One gh, three different calls: the two status reads around the mutation
	// answer properly, and the enqueue answers with a gateway body and exits 1.
	// The reply is chosen by the arguments, which is what makes the mutation the
	// call that fails.
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, fmt.Sprintf(`#!/usr/bin/env bash
for arg in "$@"; do
	if [[ "$arg" == query=*enqueuePullRequest* ]]; then
		printf '%%s' '{"message":"%[1]s","status":"502"}'
		printf 'gh: %[1]s\n' >&2
		exit 1
	fi
done
reads=$(dirname "$0")/status-reads
count=$(cat "$reads" 2>/dev/null | wc -l)
printf 'x\n' >>"$reads"
if [ "$count" -eq 0 ]; then
	printf '%%s' '{"data":{"repository":{"pullRequest":{"id":"PR_6499","state":"OPEN","baseRefName":"main","mergeQueueEntry":null}}}}'
else
	printf '%%s' '{"data":{"repository":{"pullRequest":{"id":"PR_6499","state":"OPEN","baseRefName":"main","mergeQueueEntry":{"position":3,"state":"QUEUED"}}}}}'
fi
`, detail))
	c := GHClient{GH: gh, GroupFile: filepath.Join(dir, "group")}

	// The client's own classification, before the run acts on it.
	_, enqueueErr := c.Enqueue(context.Background(), "prime-radiant-inc/evener", "PR_6499", false)
	if enqueueErr == nil {
		t.Fatal("an enqueue that exited 1 was reported as success")
	}
	if _, isRefusal := errors.AsType[*RefusalError](enqueueErr); isRefusal {
		t.Fatalf("error = %v, reported as a refusal: a gateway's 502 body is not GitHub declining the mutation", enqueueErr)
	}
	if !errors.Is(enqueueErr, ErrOutcomeUnknown) {
		t.Fatalf("error = %v, want ErrOutcomeUnknown: a whole JSON body that names no error is no answer at all, and calling it a failure is what reported an accepted enqueue as refused", enqueueErr)
	}
	// The diagnostic is carried through, checked against an opaque token this
	// test chose rather than against production copy: what is being pinned is
	// that the reader is handed whatever gh said, not that any particular
	// wording survived.
	if !strings.Contains(enqueueErr.Error(), detail) {
		t.Fatalf("error = %v, want the detail this fixture emitted (%s) carried: the operator needs to read what answered, and dropping it leaves a 502 with no account of itself", enqueueErr, detail)
	}

	// And the run reconciles it rather than reporting a refusal. --wait 0 keeps
	// this to the confirmation read: the mutation is unknown, the confirmation
	// finds the entry, and the outcome is the position.
	if err := os.WriteFile(filepath.Join(dir, "status-reads"), nil, 0o600); err != nil {
		t.Fatalf("reset the status-read counter: %v", err)
	}
	out, exitErr := Execute(context.Background(), opts(0), c, SystemClock)
	if exitErr != nil {
		t.Fatalf("Execute: %v, want the queue's entry reported: the gateway body left the outcome unknown, so the read decides and it found the PR queued", exitErr)
	}
	if out.Kind != Queued || out.Position != 3 {
		t.Fatalf("outcome = %+v, want Queued at position 3", out)
	}
}

// TestGHPublishRefusesAPlantedSymlink pins that the publisher cannot be made to
// truncate a file an attacker chose.
//
// The handle's name is known in advance, and the directory it lives in may be a
// shared TMPDIR on a host that permits symlink traversal. A local user who
// pre-creates that name as a link to a file the operator can write would have
// the publisher truncate that file. The publisher writes to a fresh O_EXCL file
// and renames it over the handle, so a planted link is replaced rather than
// followed.
//
// The link is planted at two names: the handle itself, and the staging name a
// publisher that builds its temporary as `path + ".tmp"` would write through.
// The second is the one that discriminates: rename replaces the handle rather
// than following it, so a link planted only there was never the danger, while a
// plain write follows the staging name.
//
// The oracle is the victim file's bytes, not an error: a publisher that refused
// by failing would pass an error check and leave the operator's file intact by
// accident, and the point is that the handle still gets published.
func TestGHPublishRefusesAPlantedSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	const original = "keep these bytes\n"
	if err := os.WriteFile(victim, []byte(original), 0o600); err != nil {
		t.Fatalf("write the victim file: %v", err)
	}
	handle := filepath.Join(dir, "gh-group")
	// The planted links: the handle, and the staging name beside it.
	for _, name := range []string{handle, handle + ".tmp"} {
		if err := os.Symlink(victim, name); err != nil {
			t.Fatalf("plant the symlink at %s: %v", filepath.Base(name), err)
		}
	}
	publishGHGroup(handle, 4242)
	if body, err := os.ReadFile(victim); err != nil {
		t.Fatalf("read the victim file: %v", err)
	} else if string(body) != original {
		t.Fatalf("the victim file was truncated to %q: the publisher followed a planted symlink", body)
	}
	// And the handle is a real file holding the group, not the link any more.
	info, err := os.Lstat(handle)
	if err != nil {
		t.Fatalf("stat the handle: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("the handle is still a symlink: the publisher did not replace it")
	}
	if body, err := os.ReadFile(handle); err != nil {
		t.Fatalf("read the handle: %v", err)
	} else if got := strings.TrimSpace(string(body)); got != "4242" {
		t.Fatalf("the handle holds %q, want the published group", got)
	}
}

// TestGHPublishesItsLiveProcessGroup pins the handle the launcher needs to stop a
// call whose wrapper exited. A `gh` that is a wrapper starting the real CLI
// without `exec` then exits reparents that CLI out of the helper's tree, so the
// launcher cannot find it by walking descendants: the group id is the only thing
// that still names it. The client publishes that id while the call is in flight
// and removes it when the call ends, so the launcher never reads a stale one.
//
// The fake `gh` blocks until the release file appears, so the group the test
// reads belongs to a live process rather than to one whose group id may be
// reused. Its context is cancellable and its cleanup is registered before the
// first assertion: a failed publishing check still stops the fake, so a live
// subprocess is not left behind a test binary that has already exited.
func TestGHPublishesItsLiveProcessGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	groupFile := filepath.Join(dir, "gh-group")
	release := filepath.Join(dir, "release")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
while [ ! -e `+shellquote.Literal(release)+` ]; do sleep 0.01; done
printf '{"data":{}}'
`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		_, err := (GHClient{GH: gh, GroupFile: groupFile}).run(ctx, "api", "graphql")
		done <- err
		close(finished)
	}()
	// Registered before the readiness wait and before any assertion, so every
	// failure path below ends the fake instead of leaving it polling. The wait is
	// bounded: a gh that ignored cancellation would otherwise hold this cleanup
	// until the binary's deadline, which reads as an unrelated hang.
	//
	// It waits on finished rather than on done, so it cannot consume the result
	// the success path still has to read.
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(30 * time.Second):
			t.Errorf("the fixture gh was still running after cancellation")
		}
	})
	var published int
	testwait.Until(t, "the client to publish the live gh group", func() bool {
		body, err := os.ReadFile(groupFile)
		if err != nil {
			return false
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(string(body)))
		if err != nil {
			return false
		}
		published = parsed
		return true
	})
	if published <= 1 {
		t.Fatalf("published group %d, want the gh call's own group", published)
	}
	// The published id has to be a group the call is actually in, or a launcher
	// acting on it would signal something else.
	assertPidIsItsOwnGroup(t, published)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatalf("release the fake gh: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v, want the fake gh's answer", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after the fake gh answered")
	}
	// And the handle is gone once the call is: a group id is reused, so a file
	// left behind would point a later forced stop at an unrelated process.
	if _, err := os.Stat(groupFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the handle survived the call: stat = %v", err)
	}
}

// The parsers below decode exactly the answers `gh api graphql` and `gh run
// list` give, keyed by GitHub's camelCase field names. These are the data
// seam: a fixture of GitHub's own JSON, not a subprocess standing in for gh.

// TestParseStatusReadsTheQueueEntryAndBase pins the fields the decisions act
// on: the PR id and state, its base branch, its merge commit and its queue
// entry, all out of one query.
func TestParseStatusReadsTheQueueEntryAndBase(t *testing.T) {
	t.Parallel()
	st, err := parseStatus([]byte(`{"data":{"repository":{"pullRequest":{"id":"PR_6499","state":"OPEN","baseRefName":"main","mergeCommit":null,"mergeQueueEntry":{"position":3,"state":"QUEUED"}}}}}`))
	if err != nil {
		t.Fatalf("parseStatus: %v", err)
	}
	if st.ID != "PR_6499" || st.State != "OPEN" || st.Base != "main" {
		t.Fatalf("status = %+v, want id PR_6499, OPEN, base main", st)
	}
	if st.Entry == nil || st.Entry.Position != 3 || st.Entry.State != "QUEUED" {
		t.Fatalf("entry = %+v, want position 3 in QUEUED", st.Entry)
	}
	if st.MergeCommit != nil {
		t.Fatalf("mergeCommit = %v, want nil for a null answer", *st.MergeCommit)
	}
}

// TestParseStatusReadsAMergeCommitAndAbsentEntry pins the other half of the
// optional fields: a MERGED PR carries a merge commit, and a PR that is not
// queued has no entry at all. A null mergeCommit is not an error.
func TestParseStatusReadsAMergeCommitAndAbsentEntry(t *testing.T) {
	t.Parallel()
	st, err := parseStatus([]byte(`{"data":{"repository":{"pullRequest":{"id":"PR_1","state":"MERGED","baseRefName":"main","mergeCommit":{"oid":"deadbeef"},"mergeQueueEntry":null}}}}`))
	if err != nil {
		t.Fatalf("parseStatus: %v", err)
	}
	if st.Entry != nil {
		t.Fatalf("entry = %+v, want nil for a null answer", st.Entry)
	}
	if st.MergeSHA() != "deadbeef" {
		t.Fatalf("MergeSHA() = %q, want deadbeef", st.MergeSHA())
	}
}

// TestParseStatusRefusesAMissingPullRequest pins that an answer with no pull
// request is an error: reading it as an empty status would enqueue an empty id.
func TestParseStatusRefusesAMissingPullRequest(t *testing.T) {
	t.Parallel()
	if _, err := parseStatus([]byte(`{"data":{"repository":{"pullRequest":null}}}`)); err == nil {
		t.Fatal("a null pullRequest must be an error")
	}
}

// TestParseStatus covers the fields the decisions act on: the PR id and state,
// its base branch, its merge commit and its queue entry, all out of one query,
// and refuses an answer with no pull request.
func TestParseStatus(t *testing.T) {
	sha := "deadbeef"
	cases := []struct {
		name         string
		body         string
		wantErr      bool
		wantID       string
		wantState    string
		wantBase     string
		wantEntry    *QueueEntry
		wantMergeSHA *string
	}{
		{
			name:      "reads the queue entry and base",
			body:      `{"data":{"repository":{"pullRequest":{"id":"PR_6499","state":"OPEN","baseRefName":"main","mergeCommit":null,"mergeQueueEntry":{"position":3,"state":"QUEUED"}}}}}`,
			wantID:    "PR_6499",
			wantState: "OPEN",
			wantBase:  "main",
			wantEntry: &QueueEntry{Position: 3, State: "QUEUED"},
		},
		{
			name:         "reads a merge commit and absent entry",
			body:         `{"data":{"repository":{"pullRequest":{"id":"PR_1","state":"MERGED","baseRefName":"main","mergeCommit":{"oid":"deadbeef"},"mergeQueueEntry":null}}}}`,
			wantEntry:    nil,
			wantMergeSHA: &sha,
		},
		{
			name:    "refuses a missing pull request",
			body:    `{"data":{"repository":{"pullRequest":null}}}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := parseStatus([]byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatal("a null pullRequest must be an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseStatus: %v", err)
			}
			if tc.wantID != "" && (st.ID != tc.wantID || st.State != tc.wantState || st.Base != tc.wantBase) {
				t.Fatalf("status = %+v, want id %s, %s, base %s", st, tc.wantID, tc.wantState, tc.wantBase)
			}
			if tc.wantEntry == nil {
				if st.Entry != nil {
					t.Fatalf("entry = %+v, want nil for a null answer", st.Entry)
				}
			} else if st.Entry == nil || st.Entry.Position != tc.wantEntry.Position || st.Entry.State != tc.wantEntry.State {
				t.Fatalf("entry = %+v, want position %d in %s", st.Entry, tc.wantEntry.Position, tc.wantEntry.State)
			}
			if tc.wantMergeSHA == nil {
				if st.MergeCommit != nil {
					t.Fatalf("mergeCommit = %v, want nil for a null answer", *st.MergeCommit)
				}
			} else if st.MergeSHA() != *tc.wantMergeSHA {
				t.Fatalf("MergeSHA() = %q, want %s", st.MergeSHA(), *tc.wantMergeSHA)
			}
		})
	}
}

// TestParseMergedCommitReadsThePRsOwnState pins that the PR's own state, not
// the queue snapshot, is what says MERGED, and a non-MERGED state is not a
// merge.
func TestParseMergedCommitReadsThePRsOwnState(t *testing.T) {
	t.Parallel()
	sha, merged, err := parseMergedCommit([]byte(`{"state":"MERGED","mergeCommit":{"oid":"cafe"}}`))
	if err != nil || !merged || sha != "cafe" {
		t.Fatalf("parseMergedCommit = %q, %v, %v; want cafe, true, nil", sha, merged, err)
	}
	sha, merged, err = parseMergedCommit([]byte(`{"state":"OPEN","mergeCommit":null}`))
	if err != nil {
		t.Fatalf("parseMergedCommit: %v", err)
	}
	if merged || sha != "" {
		t.Fatalf("parseMergedCommit = %q, %v; a non-MERGED state is not a merge", sha, merged)
	}
}

// TestParseDropEventReadsTheQueuesOwnReason pins the field the drop class is
// decided from, and the one the staleness check needs.
func TestParseDropEventReadsTheQueuesOwnReason(t *testing.T) {
	t.Parallel()
	event, err := parseDropEvent([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"createdAt":"2026-11-17T12:00:00Z","reason":"failed_checks"}]}}}}}`))
	if err != nil {
		t.Fatalf("parseDropEvent: %v", err)
	}
	if event == nil {
		t.Fatal("parseDropEvent returned no event for a timeline with one")
	}
	if event.Reason != "failed_checks" {
		t.Fatalf("Reason = %q, want failed_checks", event.Reason)
	}
	if want := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC); !event.CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %v, want %v", event.CreatedAt, want)
	}
}

// TestParseDropEventReadsAnEmptyTimelineAsNone pins the no-event answer: nil,
// not an error and not an empty event with a zero timestamp that the staleness
// check would treat as ancient.
func TestParseDropEventReadsAnEmptyTimelineAsNone(t *testing.T) {
	t.Parallel()
	event, err := parseDropEvent([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[]}}}}}`))
	if err != nil {
		t.Fatalf("parseDropEvent: %v", err)
	}
	if event != nil {
		t.Fatalf("event = %+v, want nil for an empty timeline", event)
	}
}

// TestParseDropEventReadsANullNodeAsNone pins the literal null the API sends
// when the selected timeline item is not a removal event. Decoded into a struct
// rather than a pointer it arrives as a zero value, and the empty timestamp then
// reads as a malformed removal event -- an absent event reported as an
// unreadable one, which is the difference between "nothing to explain" and "the
// reason could not be read".
func TestParseDropEventReadsANullNodeAsNone(t *testing.T) {
	t.Parallel()
	event, err := parseDropEvent([]byte(`{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[null]}}}}}`))
	if err != nil {
		t.Fatalf("parseDropEvent: %v", err)
	}
	if event != nil {
		t.Fatalf("event = %+v, want nil for a null node", event)
	}
}

// TestParseDropEvent covers the removal-event parser: one timeline node's
// timestamp and reason, and the nil event for an empty timeline or a null node.
func TestParseDropEvent(t *testing.T) {
	wantTime := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		body       string
		wantNil    bool
		wantReason string
		wantTime   time.Time
	}{
		{
			name:       "reads the queues own reason",
			body:       `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"createdAt":"2026-11-17T12:00:00Z","reason":"failed_checks"}]}}}}}`,
			wantReason: "failed_checks",
			wantTime:   wantTime,
		},
		{
			name:    "reads an empty timeline as none",
			body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[]}}}}}`,
			wantNil: true,
		},
		{
			name:    "reads a null node as none",
			body:    `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[null]}}}}}`,
			wantNil: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event, err := parseDropEvent([]byte(tc.body))
			if err != nil {
				t.Fatalf("parseDropEvent: %v", err)
			}
			if tc.wantNil {
				if event != nil {
					t.Fatalf("event = %+v, want nil for no timeline event", event)
				}
				return
			}
			if event == nil {
				t.Fatal("parseDropEvent returned no event for a timeline with one")
			}
			if event.Reason != tc.wantReason {
				t.Fatalf("Reason = %q, want %s", event.Reason, tc.wantReason)
			}
			if !event.CreatedAt.Equal(tc.wantTime) {
				t.Fatalf("CreatedAt = %v, want %v", event.CreatedAt, tc.wantTime)
			}
		})
	}
}

// TestParseRunsReadsGhsCamelCaseFields pins that `gh run list`'s own JSON keys
// decode: databaseId, url, conclusion, headBranch and headSha are what the
// prefix match, the run line and the candidate checks page read.
func TestParseRunsReadsGhsCamelCaseFields(t *testing.T) {
	t.Parallel()
	runs, err := parseRuns([]byte(`[{"databaseId":123456789,"url":"https://example.invalid/run","conclusion":"failure","headBranch":"gh-readonly-queue/main/pr-6499-abc","headSha":"deadbeef"}]`))
	if err != nil {
		t.Fatalf("parseRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %v, want one", runs)
	}
	got := runs[0]
	if got.DatabaseID != 123456789 || got.URL != "https://example.invalid/run" ||
		got.Conclusion != "failure" || got.HeadBranch != "gh-readonly-queue/main/pr-6499-abc" ||
		got.HeadSHA != "deadbeef" {
		t.Fatalf("run = %+v, want the fixture's five fields", got)
	}
}

// TestSplitRepoRefusesANonOwnerNameRepo pins the argument check the two
// owner/name queries need: splitting "evener" would send an empty name and ask
// GitHub about a repository that does not exist.
func TestSplitRepoRefusesANonOwnerNameRepo(t *testing.T) {
	t.Parallel()
	for _, repo := range []string{"evener", "/evener", "evener/", ""} {
		if _, _, err := splitRepo(repo); err == nil {
			t.Fatalf("splitRepo(%q) succeeded; want a refusal", repo)
		}
	}
	owner, name, err := splitRepo("prime-radiant-inc/evener")
	if err != nil || owner != "prime-radiant-inc" || name != "evener" {
		t.Fatalf("splitRepo = %q, %q, %v; want prime-radiant-inc, evener, nil", owner, name, err)
	}
}

// TestRunRefRendersTheResolvedRunOrThePrefix pins the two renderings a drop
// reason can carry, and that an unresolved lookup names the prefix rather than
// a run it did not find.
func TestRunRefRendersTheResolvedRunOrThePrefix(t *testing.T) {
	t.Parallel()
	resolved := RunRef{Group: &GroupRun{DatabaseID: 42, URL: "https://example.invalid/42", Conclusion: "failure"}}
	if got := resolved.String(); !strings.Contains(got, "42") || !strings.Contains(got, "https://example.invalid/42") {
		t.Fatalf("resolved rendering = %q, want the run id and URL", got)
	}
	if got := (RunRef{Prefix: "gh-readonly-queue/main/pr-1-"}).String(); !strings.Contains(got, "gh-readonly-queue/main/pr-1-") {
		t.Fatalf("prefix rendering = %q, want the prefix", got)
	}
	if got := (RunRef{ChecksURL: "https://example.invalid/checks"}).String(); !strings.Contains(got, "https://example.invalid/checks") {
		t.Fatalf("checks page rendering = %q, want the URL", got)
	}
	// A reference with neither a run nor a prefix still renders something an
	// operator can read; it is asserted as non-empty rather than compared with
	// the production phrase, which would only re-read the source. The no-base
	// case's real claim -- no run and no prefix -- is pinned by
	// TestDropWithoutABaseSkipsTheRunLookup.
	if got := (RunRef{}).String(); got == "" {
		t.Fatal("empty rendering = \"\", want a readable fallback")
	}
}

// TestGraphqlRefusalWantsRejectionTypesNotJustAType pins that a typed,
// pathless error is not by itself a definitive refusal: only the types that
// establish a REQUEST-level rejection count. An execution-time type such as
// INTERNAL names a failure while running the request, so the write may already
// have landed, and an unrecognized type is not evidence of rejection.
func TestGraphqlRefusalWantsRejectionTypesNotJustAType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		body      string
		want      bool
		rationale string
	}{
		{
			name:      "an execution-time INTERNAL is not a refusal",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"INTERNAL","message":"something went wrong while running the mutation"}]}`,
			want:      false,
			rationale: "INTERNAL names a failure while running the request, so the write may already have landed",
		},
		{
			name:      "an unrecognized type is not a refusal",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"SOMETHING_NEW","message":"..."}]}`,
			want:      false,
			rationale: "a classification this reader has not seen establish rejection is not evidence of one",
		},
		{
			name:      "UNPROCESSABLE is still a refusal",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"UNPROCESSABLE","message":"protected branch"}]}`,
			want:      true,
			rationale: "a request-level rejection is decided before the mutation runs",
		},
		{
			name:      "UNAUTHENTICATED is a refusal too",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"UNAUTHENTICATED","message":"bad credentials"}]}`,
			want:      true,
			rationale: "the request was declined before anything was executed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg, got := graphqlRefusal([]byte(tc.body))
			if got != tc.want {
				t.Fatalf("graphqlRefusal(%s) = %q, %v, want a refusal of %v: %s", tc.body, msg, got, tc.want, tc.rationale)
			}
		})
	}
}

// TestGraphqlRefusal covers what makes a reply a definitive refusal: a
// nonempty message on a pathless error whose type establishes a request-level
// rejection. A field-resolution error, an untyped failure, an execution-time
// type, an unrecognized type, a body with no errors or an empty errors array is
// not a refusal.
func TestGraphqlRefusal(t *testing.T) {
	const defaultRationale = "reading this the other way either skips the read-back for a write that may have landed or spends one on a request GitHub declined"
	for _, tc := range []struct {
		name      string
		body      string
		want      bool
		rationale string
	}{
		{
			name:      "a request-level rejection is a refusal",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"UNPROCESSABLE","message":"protected branch"}]}`,
			want:      true,
			rationale: "a request-level rejection is decided before the mutation runs",
		},
		{
			name: "another request-level type is a refusal too",
			body: `{"data":{"enqueuePullRequest":null},"errors":[{"type":"FORBIDDEN","message":"not authorized to jump the queue"}]}`,
			want: true,
		},
		{
			name: "a field-resolution error is not",
			body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":3}}},"errors":[{"type":"INTERNAL","path":["enqueuePullRequest"],"message":"something went wrong"}]}`,
			want: false,
		},
		{
			name: "an untyped execution failure is not",
			body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":3}}},"errors":[{"message":"internal error"}]}`,
			want: false,
		},
		{
			name: "a whole body with no errors is not",
			body: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":3}}}}`,
			want: false,
		},
		{
			name: "an empty errors array is not",
			body: `{"data":{"enqueuePullRequest":null},"errors":[]}`,
			want: false,
		},
		{
			name:      "an execution-time INTERNAL is not a refusal",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"INTERNAL","message":"something went wrong while running the mutation"}]}`,
			want:      false,
			rationale: "INTERNAL names a failure while running the request, so the write may already have landed",
		},
		{
			name:      "an unrecognized type is not a refusal",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"SOMETHING_NEW","message":"..."}]}`,
			want:      false,
			rationale: "a classification this reader has not seen establish rejection is not evidence of one",
		},
		{
			name:      "UNAUTHENTICATED is a refusal too",
			body:      `{"data":{"enqueuePullRequest":null},"errors":[{"type":"UNAUTHENTICATED","message":"bad credentials"}]}`,
			want:      true,
			rationale: "the request was declined before anything was executed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg, got := graphqlRefusal([]byte(tc.body))
			if got != tc.want {
				rationale := tc.rationale
				if rationale == "" {
					rationale = defaultRationale
				}
				t.Fatalf("graphqlRefusal(%s) = %q, %v, want a refusal of %v: %s", tc.body, msg, got, tc.want, rationale)
			}
		})
	}
}

// TestACleanExitWithAWholeReplySurvivesTheDeadlineRace pins that the client
// trusts the child's own status over the context's timing: a context that
// expires while the child exits makes Wait report the context's error rather
// than the child's status, so a complete reply from a cleanly exited child
// survives the deadline race.
//
// The predicate is driven directly: the state it distinguishes is a race whose
// losing side a test cannot schedule, and what matters is which of the two facts
// the client trusts -- the child's own status, or the context's timing.
func TestACleanExitWithAWholeReplySurvivesTheDeadlineRace(t *testing.T) {
	t.Parallel()
	// A child that exited zero is described by a ProcessState whose Exited and
	// ExitCode agree; the fields are not settable, so the states are made by
	// running the smallest possible processes.
	clean := exitedProcess(t, 0)
	failed := exitedProcess(t, 1)
	complete := []byte(`{"state":"MERGED","mergeCommit":{"oid":"abc"}}`)
	incomplete := []byte(`{"state":"MERG`)

	if !cleanReplySurvives(context.DeadlineExceeded, clean, complete) {
		t.Fatal("a cleanly exited child with a whole reply was called a failed read: the deadline raced Wait and the answer was discarded")
	}
	if cleanReplySurvives(context.DeadlineExceeded, failed, complete) {
		t.Fatal("a child that exited non-zero with a whole reply was called a clean read: its error is its own answer")
	}
	if cleanReplySurvives(context.DeadlineExceeded, clean, incomplete) {
		t.Fatal("a cleanly exited child whose reply was cut off was called a whole reply: there is nothing usable in it")
	}
	if cleanReplySurvives(nil, clean, complete) {
		t.Fatal("a read that reported no error was routed through the race rule: there is no race to decide")
	}
}

// exitedProcess runs `/bin/true` or `/bin/false` to obtain a ProcessState for the
// exit code. The struct cannot be built by hand and its fields are unexported.
func exitedProcess(t *testing.T, code int) *os.ProcessState {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exit "+strconv.Itoa(code))
	if err := cmd.Run(); err != nil && code == 0 {
		t.Fatalf("run the exit-%d probe: %v", code, err)
	}
	return cmd.ProcessState
}

// readDeadline is a context whose deadline fires when the fixture says so.
//
// The ending the deadline rule is about -- a wrapper that wrote a whole reply and
// was then killed by the read's allowance during cleanup -- is a race with the
// wall clock, and a test that staged it with a real timeout would depend on the
// host being fast enough to start a shell before it fired. The moment is
// therefore chosen: the wrapper signals that it has written, and the fixture then
// reports the deadline. Everything else is real -- a subprocess, a group kill, and
// the captured output -- and Err reports the same context.DeadlineExceeded a
// timed-out context does.
type readDeadline struct {
	context.Context
	done chan struct{}
	err  error
}

func newReadDeadline(parent context.Context) *readDeadline {
	return &readDeadline{Context: parent, done: make(chan struct{})}
}

func (d *readDeadline) Done() <-chan struct{} { return d.done }

func (d *readDeadline) Err() error {
	select {
	case <-d.done:
		return d.err
	default:
		return nil
	}
}

// fire ends the context with err, as a deadline or a cancellation would.
func (d *readDeadline) fire(err error) {
	d.err = err
	close(d.done)
}

// runUntilTheWrapperHasWritten starts call and fires its read deadline once the
// wrapper has published the marker it writes after its reply, so the reply is in
// the captured pipe before the group is killed.
func runUntilTheWrapperHasWritten(t *testing.T, marker string, ending error, call func(context.Context) error) error {
	t.Helper()
	ctx := newReadDeadline(context.Background())
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	testwait.Until(t, "the wrapper to write its reply", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
	ctx.fire(ending)
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the read did not return after its deadline fired")
		return nil
	}
}

// TestGHDeadlineTerminatedReadKeepsACompleteReply pins that a read whose own
// allowance ended the process still answers when the reply arrived whole.
//
// The allowance bounds how long the caller waits for an answer, and it does not
// unread one that arrived. A gh wrapper can write the whole reply and then be
// killed during cleanup; run hands those bytes back beside the process error, and
// a caller that discards them reports a timeout or a lookup failure for a query
// that was answered -- the final observation reporting a timeout immediately
// after receiving the MERGED reply is the sharpest case.
//
// Every read query is covered, because each one discarded its captured bytes the
// same way.
func TestGHDeadlineTerminatedReadKeepsACompleteReply(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		args   string
		body   string
		verify func(t *testing.T, c GHClient, marker string)
	}{
		{
			name: "MergedCommit",
			args: "pr view",
			body: `{"state":"MERGED","mergeCommit":{"oid":"cafe"}}`,
			verify: func(t *testing.T, c GHClient, marker string) {
				t.Helper()
				var sha string
				var merged bool
				err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
					var err error
					sha, merged, err = c.MergedCommit(ctx, "prime-radiant-inc/evener", "6499")
					return err
				})
				if err != nil {
					t.Fatalf("MergedCommit: %v, want the MERGED reply the wrapper wrote before the deadline killed it: discarding it reports a timeout for a query that was answered", err)
				}
				if !merged || sha != "cafe" {
					t.Fatalf("MergedCommit = %q, %v, want cafe, true", sha, merged)
				}
			},
		},
		{
			name: "Status",
			args: "api graphql",
			body: `{"data":{"repository":{"pullRequest":{"id":"PR_6499","state":"MERGED","baseRefName":"main","mergeCommit":{"oid":"cafe"},"mergeQueueEntry":null}}}}`,
			verify: func(t *testing.T, c GHClient, marker string) {
				t.Helper()
				var st Status
				err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
					var err error
					st, err = c.Status(ctx, "prime-radiant-inc/evener", "6499")
					return err
				})
				if err != nil {
					t.Fatalf("Status: %v, want the status reply that arrived before the deadline: the query was answered", err)
				}
				if st.ID != "PR_6499" || st.State != mergedState || st.Base != "main" {
					t.Fatalf("Status = %+v, want PR_6499 MERGED on main", st)
				}
			},
		},
		{
			name: "QueueDrop",
			args: "api graphql",
			body: `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"createdAt":"2026-11-17T12:00:00Z","reason":"failed_checks"}]}}}}}`,
			verify: func(t *testing.T, c GHClient, marker string) {
				t.Helper()
				var event *DropEvent
				err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
					var err error
					event, err = c.QueueDrop(ctx, "prime-radiant-inc/evener", "6499")
					return err
				})
				if err != nil {
					t.Fatalf("QueueDrop: %v, want the removal event that arrived before the deadline", err)
				}
				if event == nil || event.Reason != "failed_checks" {
					t.Fatalf("QueueDrop = %+v, want the failed_checks removal event", event)
				}
			},
		},
		{
			name: "MergeGroupRuns",
			args: "run list",
			body: `[{"databaseId":7,"url":"https://example.invalid/run","conclusion":"failure","headBranch":"gh-readonly-queue/main/pr-6499-abc"}]`,
			verify: func(t *testing.T, c GHClient, marker string) {
				t.Helper()
				var runs []GroupRun
				err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
					var err error
					runs, err = c.MergeGroupRuns(ctx, "prime-radiant-inc/evener")
					return err
				})
				if err != nil {
					t.Fatalf("MergeGroupRuns: %v, want the run list that arrived before the deadline", err)
				}
				if len(runs) != 1 || runs[0].DatabaseID != 7 {
					t.Fatalf("MergeGroupRuns = %+v, want the one run the wrapper listed", runs)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c, marker := writeHangingReply(t, dir, tc.body)
			tc.verify(t, c, marker)
		})
	}
}

// TestGHDeadlineTerminatedReadKeepsNoUnusableReply pins the other side of the
// rule: a deadline that killed a read whose reply was cut off, absent or not the
// query's answer is still the read failing.
//
// The parser is what decides usable, so a body that decodes to "no such pull
// request" is not an answer to report as one. Nothing is invented from bytes that
// do not carry the query's result.
func TestGHDeadlineTerminatedReadKeepsNoUnusableReply(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "no reply at all", body: ""},
		{name: "a reply cut off mid-write", body: `{"state":"MERG`},
		{name: "a reply that names no pull request", body: `{"data":{"repository":{"pullRequest":null}}}`},
		{name: "a decodable body the status query cannot use", body: `{"message":"Server Error","status":"502"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c, marker := writeHangingReply(t, dir, tc.body)
			st, err := statusUntilTheWrapperHasWritten(t, c, marker)
			if err == nil {
				t.Fatalf("Status accepted %q as a reply and returned %+v: a deadline that killed an unusable answer is the read failing", tc.body, st)
			}
		})
	}
}

// TestGHDeadlineTerminatedReplyMustBeShapedLikeTheQuerysAnswer pins that a
// recovered reply is the query's own answer, not merely decodable JSON.
//
// Every parser this client writes ignores fields it did not ask for, which is
// what lets GitHub add them. It also means a gateway's diagnostic decodes
// cleanly into any of them. Reading one as a result reports a state the queue was
// never asked about -- "not merged" for a request that failed in front of
// GitHub -- so the recovery asks for the shape as well as the syntax.
func TestGHDeadlineTerminatedReplyMustBeShapedLikeTheQuerysAnswer(t *testing.T) {
	t.Parallel()
	const gateway = `{"message":"Server Error","status":"502"}`
	for _, tc := range []struct {
		name   string
		body   string
		verify func(t *testing.T, c GHClient, marker string)
	}{
		{
			name: "MergedCommit refuses a body with no state",
			body: gateway,
			verify: func(t *testing.T, c GHClient, marker string) {
				t.Helper()
				err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
					_, _, err := c.MergedCommit(ctx, "prime-radiant-inc/evener", "6499")
					return err
				})
				if err == nil {
					t.Fatal("MergedCommit reported a non-merged pull request from a gateway body: the reply carries no state, so the pull request was never read")
				}
			},
		},
		{
			name: "QueueDrop refuses a body with no data",
			body: gateway,
			verify: func(t *testing.T, c GHClient, marker string) {
				t.Helper()
				err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
					_, err := c.QueueDrop(ctx, "prime-radiant-inc/evener", "6499")
					return err
				})
				if err == nil {
					t.Fatal("QueueDrop read a gateway body as a timeline with no removal event: nothing in it answers the query")
				}
			},
		},
		{
			name: "MergeGroupRuns refuses a body that is not a list",
			body: `null`,
			verify: func(t *testing.T, c GHClient, marker string) {
				t.Helper()
				err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
					_, err := c.MergeGroupRuns(ctx, "prime-radiant-inc/evener")
					return err
				})
				if err == nil {
					t.Fatal("MergeGroupRuns read a null body as an empty run list: the reply is not the list the query asked for")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c, marker := writeHangingReply(t, dir, tc.body)
			tc.verify(t, c, marker)
		})
	}
}

// writeHangingReply installs a fake gh that writes body, creates a marker file,
// and then hangs until the test's deadline or cancellation kills it.
func writeHangingReply(t *testing.T, dir, body string) (GHClient, string) {
	t.Helper()
	marker := filepath.Join(dir, "replied")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
printf '%s' `+shellquote.Literal(body)+`
: > `+shellquote.Literal(marker)+`
while :; do sleep 0.05; done
`)
	return GHClient{GH: gh, GroupFile: filepath.Join(dir, "group")}, marker
}

// statusUntilTheWrapperHasWritten is runUntilTheWrapperHasWritten for a Status
// read, which returns two values.
func statusUntilTheWrapperHasWritten(t *testing.T, c GHClient, marker string) (Status, error) {
	t.Helper()
	var st Status
	err := runUntilTheWrapperHasWritten(t, marker, context.DeadlineExceeded, func(ctx context.Context) error {
		var err error
		st, err = c.Status(ctx, "prime-radiant-inc/evener", "6499")
		return err
	})
	return st, err
}

// TestGHDeadlineTerminatedReadStillHonoursCancellation pins that the operator's
// cancellation outranks a reply, whatever the deadline rule does.
//
// The deadline rule covers the read's own allowance, which the operator did not
// cause. A cancelled invocation is the operator stopping the call, and an answer
// reported from it tells them a wait they stopped reached its own conclusion.
func TestGHDeadlineTerminatedReadStillHonoursCancellation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, marker := writeHangingReply(t, dir, `{"state":"MERGED","mergeCommit":{"oid":"cafe"}}`)
	err := runUntilTheWrapperHasWritten(t, marker, context.Canceled, func(ctx context.Context) error {
		_, _, err := c.MergedCommit(ctx, "prime-radiant-inc/evener", "6499")
		return err
	})
	if err == nil {
		t.Fatal("a cancelled read returned the reply as an answer: the operator stopped the call and an answer reported from it says the wait reached its own conclusion")
	}
}

// TestGHNonzeroExitWithALiveContextKeepsItsError pins that a call that reached
// its own non-zero exit under a live context failed on its own terms.
//
// Nothing about the context killed it, so there is no deadline to blame and no
// reason to read a body past the exit status: the call's failure is its answer,
// and reporting the bytes beside it as a result would turn a stated failure into
// an observation about the queue.
func TestGHNonzeroExitWithALiveContextKeepsItsError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
printf '%s' '{"state":"MERGED","mergeCommit":{"oid":"cafe"}}'
exit 1
`)
	c := GHClient{GH: gh, GroupFile: filepath.Join(dir, "group")}
	sha, merged, err := c.MergedCommit(context.Background(), "prime-radiant-inc/evener", "6499")
	if err == nil {
		t.Fatalf("MergedCommit = %q, %v, nil from a call that exited non-zero: its own exit is its answer, and a body printed past it is not an observation about the queue", sha, merged)
	}
	if sha != "" || merged {
		t.Fatalf("MergedCommit returned %q, %v beside the error: a failed call's bytes are not a result", sha, merged)
	}
}

// TestGHNonzeroExitKeepsTheEntryTheMutationReported pins that a reply that both
// performed the mutation and reported an error is still the record of the
// write.
//
// GitHub answers this shape when it applies the mutation and then fails to
// resolve a returned field: `{"data":{"enqueuePullRequest":{"mergeQueueEntry":
// {"position":7}}},"errors":[{"message":"...","path":["enqueuePullRequest"]}]}`,
// and gh prints it on stdout and exits non-zero. Keeping stdout on a non-zero
// exit preserves the entry, so a concurrent push that rebuilds the merge group
// before the confirmation read does not turn a confirmed write into an enqueue
// failure that skips the drop diagnostics.
//
// Driven through Execute as well as the client, because the entry is only worth
// preserving if the run uses it: the client keeps the entry through the failed
// exit, and the run reports the drop instead of a failed enqueue.
func TestGHNonzeroExitKeepsTheEntryTheMutationReported(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	// The mutation performs the write and reports a field-resolution error in the
	// same reply, then exits non-zero. A field-resolution error carries a path and
	// no type, so graphqlRefusal does not call it a refusal -- the outcome stays
	// unknown and the entry is the data that resolves it.
	writeExecutable(t, gh, `#!/usr/bin/env bash
for arg in "$@"; do
	if [[ "$arg" == query=*enqueuePullRequest* ]]; then
		printf '%s' '{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":7,"state":"QUEUED"}}},"errors":[{"message":"field resolution failed","path":["enqueuePullRequest"]}]}'
		exit 1
	fi
done
for arg in "$@"; do
	if [[ "$arg" == "view" ]]; then
		printf '%s' '{"state":"OPEN","mergeCommit":null}'
		exit 0
	fi
done
# The confirmation reads find the PR open with no entry: a concurrent push
# rebuilt the merge group, which is exactly the case the saved entry is for.
printf '%s' '{"data":{"repository":{"pullRequest":{"id":"PR_6499","state":"OPEN","baseRefName":"main","mergeQueueEntry":null}}}}'
`)
	c := GHClient{GH: gh, GroupFile: filepath.Join(dir, "group")}

	// The client's own answer: the entry survives the nonzero exit.
	entry, err := c.Enqueue(context.Background(), "prime-radiant-inc/evener", "PR_6499", false)
	if err == nil {
		t.Fatal("an enqueue that exited non-zero was reported as success")
	}
	if _, isRefusal := errors.AsType[*RefusalError](err); isRefusal {
		t.Fatalf("error = %v, reported as a refusal: a field-resolution error says GitHub ran the mutation and failed to build the reply", err)
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("error = %v, want ErrOutcomeUnknown: nothing in a field-resolution error establishes whether the write landed", err)
	}
	if entry == nil {
		t.Fatal("the mutation's reply named a queue entry and it was discarded with the exit status")
	}
	if entry.Position != 7 || entry.State != "QUEUED" {
		t.Fatalf("entry = %+v, want position 7 QUEUED: that is the record of where GitHub put the pull request", entry)
	}

	// And the run acts on it: the enqueue's outcome is unknown, the read finds the
	// entry gone, and the reply is what makes that a drop rather than a failure.
	out, exitErr := Execute(context.Background(), opts(0), c, SystemClock)
	if exitErr != nil {
		t.Fatalf("Execute: %v, want the drop reported: the mutation's reply named an entry, so a read that finds it gone is the queue having removed it", exitErr)
	}
	if out.Kind != Dropped {
		t.Fatalf("outcome = %+v, want Dropped", out)
	}
}

// channelFile returns a read-write descriptor on an unlinked FIFO: one
// descriptor both sides can reach, which is what a case running the client and
// its reader in one process needs. Opening both ways makes the open and every
// later write non-blocking, and the unlink removes the last name so the
// descriptor is the only handle.
//
// The launcher mints the channel as an unlinked regular file instead, with a
// separate descriptor for each direction -- see channelRegularFile for that
// shape. The cases here are about the gate and the publication protocol, not
// about the file type, and the drain's end-of-file behaviour is pinned by the
// script's own suite.
func channelFile(t *testing.T, dir string) *os.File {
	t.Helper()
	fifo := filepath.Join(dir, "channel.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifo, err)
	}
	file, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open %s read-write: %v", fifo, err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if err := os.Remove(fifo); err != nil {
		t.Fatalf("unlink %s: %v", fifo, err)
	}
	return file
}

// channelRegularFile returns the channel in the shape scripts/ops/merge-enqueue.sh
// mints it: an empty mode-0600 regular file, opened append-only, with the name
// unlinked at once so the descriptor is the only handle.
//
// A regular file is what the helper publishes into, so a case that hands this
// descriptor to a child gives the child exactly the channel a real launch does.
// The launcher's separate read descriptor is not needed here: no case in this
// file drains the channel.
func channelRegularFile(t *testing.T, dir string) *os.File {
	t.Helper()
	path := filepath.Join(dir, "gh-group")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("create the channel %s: %v", path, err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if err := os.Remove(path); err != nil {
		t.Fatalf("unlink the channel %s: %v", path, err)
	}
	return file
}

// readChannelLine waits for one whole line on the channel and returns it without
// the newline.
//
// The descriptor is polled in non-blocking mode, which is how the launcher's own
// drain asks the same question without waiting: a read that has a line returns it,
// and one that has none reports EAGAIN. A publication is a sign, a decimal group
// id and a newline, far under any pipe buffer, so a read that succeeds has a whole
// line. It fails rather than blocking forever, so a publication that never arrives
// names itself instead of hanging the binary.
func readChannelLine(t *testing.T, file *os.File) string {
	t.Helper()
	fd := int(file.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatalf("poll the channel without blocking: %v", err)
	}
	t.Cleanup(func() { _ = syscall.SetNonblock(fd, false) })
	var line string
	testwait.UntilSeen(t, "the channel to publish a whole line", func() (bool, string) {
		body := make([]byte, 256)
		n, err := syscall.Read(fd, body)
		if err != nil {
			if err == syscall.EAGAIN {
				return false, "the channel has published nothing"
			}
			t.Fatalf("read the channel: %v", err)
		}
		if n == 0 {
			return false, "the channel has published nothing"
		}
		line = strings.TrimSuffix(string(body[:n]), "\n")
		return true, ""
	})
	return line
}

// assertPidIsItsOwnGroup fails unless pid leads the process group it runs in. A
// published or recorded id is a decision to signal a group, so an id that names
// a group some other process leads would signal something else.
func assertPidIsItsOwnGroup(t *testing.T, pid int) {
	t.Helper()
	out, err := exec.Command("ps", "-o", "pgid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		t.Fatalf("ps for the published group %d: %v", pid, err)
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(pid) {
		t.Fatalf("published %d, which is in group %s: the handle must name the call's own group", pid, got)
	}
}

// TestGHPublishesTheProcessGroupOnTheChannel pins the descriptor form of the
// launcher's handle: publication writes `+<pid>` while the call is in flight and
// `-<pid>` once it is not.
//
// The lines are read from the descriptor itself, not from a path, because the
// point of the form is that there is no path: the FIFO is unlinked before the
// write, and a reader that still sees the lines is reading the inode the launcher
// opened.
func TestGHPublishesTheProcessGroupOnTheChannel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	channel := channelFile(t, dir)
	release := filepath.Join(dir, "release")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
while [ ! -e `+shellquote.Literal(release)+` ]; do sleep 0.01; done
printf '{"data":{}}'
`)
	c := GHClient{GH: gh, GroupFD: int(channel.Fd())}
	// The context is cancellable and its cleanup is registered before the
	// publication is checked, so a failure in the assertions below stops the
	// waiting fake gh and joins the goroutine instead of leaving both behind for a
	// binary that has already reported the failure.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct {
		out []byte
		err error
	}, 1)
	// returned is closed when the call has finished, whether or not its result has
	// been read from done. The cleanup joins on this, so it works on the success
	// path -- where the result is already consumed -- as well as on a failure that
	// stopped before reading it.
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		out, err := c.run(ctx, "api", "graphql")
		done <- struct {
			out []byte
			err error
		}{out, err}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-returned:
		case <-time.After(testwait.Budget(t)):
			t.Errorf("the cancelled call did not return, so its fake gh is still running")
		}
	})
	// The fake holds the call, so the publication it made is still in flight when
	// it is read: a `+` line observed here is the group this call runs in, not a
	// leftover of one that ended.
	published := readChannelLine(t, channel)
	if !strings.HasPrefix(published, "+") {
		t.Fatalf("the channel's first line is %q, want a publication framed with the plus sign", published)
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(published, "+"))
	if err != nil || pid <= 1 {
		t.Fatalf("the channel published %q, want a positive group id: %v", published, err)
	}
	// The published id has to be a group the call is actually in, or a launcher
	// acting on it would signal something else.
	assertPidIsItsOwnGroup(t, pid)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatalf("release the fake gh: %v", err)
	}
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("run = %v, want the fake gh's answer", result.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after the fake gh answered")
	}
	// The call has answered, so its cleanup finds nothing left to stop and only
	// proves the join does not block on a finished call.
	if cleared := readChannelLine(t, channel); cleared != "-"+strconv.Itoa(pid) {
		t.Fatalf("the channel's clearing line is %q, want -%d: a group left published is one a launcher may signal after it was reused", cleared, pid)
	}
}

// TestGHGateKeepsTheCallFromRunningUntilItIsReleased pins the pre-exec gate: a
// call with a channel does not issue a request until the launcher has published
// the group it can stop.
//
// The staging is structural, not a stopwatch. The fake `gh` writes a file when it
// runs; before the gate is released the file must not exist, and after it the
// file must. A `gh` that ran early would leave the file behind and fail the first
// check.
//
// The fixture goes through the client's own command builder, so the case covers
// the wiring as well as the gate: a `run` that built an ungated command would
// start the fake at once.
func TestGHGateKeepsTheCallFromRunningUntilItIsReleased(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	channel := channelFile(t, dir)
	ran := filepath.Join(dir, "gh-ran")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
: > `+shellquote.Literal(ran)+`
printf '{"data":{}}'
`)
	c := GHClient{GH: gh, GroupFD: int(channel.Fd())}
	cmd, gate, err := c.command(context.Background(), "api", "graphql")
	if err != nil {
		t.Fatalf("build the gated call: %v", err)
	}
	if len(cmd.ExtraFiles) != 1 {
		t.Fatalf("a call with a channel built %d inherited descriptors, want one: a gate is what keeps gh from running before its group is published", len(cmd.ExtraFiles))
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the gated call: %v", err)
	}
	// The parent's read end goes with the child's copy, exactly as run does it.
	gate.closeRead()
	// Registered before the assertions so a failure stops the waiting `sh`
	// instead of leaving it behind a binary that already exited.
	t.Cleanup(func() {
		gate.close()
		_ = cmd.Wait()
	})
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the gated gh ran before the gate was released: a request nothing has published a group for cannot be stopped")
	}
	gate.release()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the released call failed: %v", err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatalf("the released gh did not run: %v", err)
	}
}

// TestGHGateRefusesTheCallWhenTheHelperDiesBeforePublishing pins the other half
// of the gate: a helper killed between the fork and the publication leaves the
// call unexecuted.
//
// Its death closes the gate's write end, the waiting `sh` reads end-of-file, and
// the fake never runs. That is the shape a SIGKILL of the helper produces, and it
// is why the gate exists: a request issued before any group was published is a
// request no launcher can stop.
func TestGHGateRefusesTheCallWhenTheHelperDiesBeforePublishing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	channel := channelFile(t, dir)
	ran := filepath.Join(dir, "gh-ran")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
: > `+shellquote.Literal(ran)+`
printf '{"data":{}}'
`)
	c := GHClient{GH: gh, GroupFD: int(channel.Fd())}
	cmd, gate, err := c.command(context.Background(), "api", "graphql")
	if err != nil {
		t.Fatalf("build the gated call: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the gated call: %v", err)
	}
	gate.closeRead()
	t.Cleanup(func() { _ = cmd.Wait() })
	// The helper's death, with no release.
	gate.close()
	if err := cmd.Wait(); err == nil {
		t.Fatal("the call reported success with the gate unreleased: a call that never ran is not an answered call")
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the gated gh ran although nothing was ever published for it: the call issued a request no launcher could stop")
	}
}

// TestGHGateResolvesTheExecutableBeforeTheShell pins where the gated call's
// executable is resolved.
//
// The gate hands the executable to `sh`, and `sh` searches PATH itself from the
// helper's working directory, which is the checkout root. A PATH holding a
// relative entry -- "." is the ordinary way to write it -- therefore let a `gh`
// in the checkout run as this call. Resolving it here applies Go's rule instead:
// a match reached through a relative PATH entry is refused with exec.ErrDot.
//
// The pair is the evidence. The relative entry is refused, and the same
// executable named by an absolute path runs: a lookup that simply failed would
// satisfy the first half while breaking every configured helper.
func TestGHGateResolvesTheExecutableBeforeTheShell(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "gh-ran")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
: > `+shellquote.Literal(ran)+`
printf '{"data":{}}'
`)
	// The relative entry, computed against this process's directory rather than
	// reached by changing it: the test binary's directory is shared with every
	// parallel case, and a chdir here would move them too.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("read the process directory: %v", err)
	}
	relative, err := filepath.Rel(cwd, dir)
	if err != nil {
		t.Fatalf("name the fixture directory relative to the process directory: %v", err)
	}
	t.Setenv("PATH", relative+string(os.PathListSeparator)+os.Getenv("PATH"))
	channel := channelFile(t, dir)
	// Measured directly first, so a pass below is this rule and not a fixture
	// that happened to have nothing to find.
	if _, lookErr := exec.LookPath("gh"); !errors.Is(lookErr, exec.ErrDot) {
		t.Fatalf("LookPath on a bare gh with a relative PATH entry = %v, want exec.ErrDot: this case cannot show the gate resolves the executable if the rule is not in force", lookErr)
	}
	t.Run("a relative path entry is refused", func(t *testing.T) {
		c := GHClient{GH: "gh", GroupFD: int(channel.Fd())}
		cmd, gate, err := c.command(context.Background(), "api", "graphql")
		if err == nil {
			// The gate was built, so the call would run: close it without a
			// release so `sh` reads end-of-file and exits before this test fails.
			gate.close()
			_ = cmd.Wait()
			t.Fatal("the gated call was built for a gh only reachable through a relative PATH entry: sh would resolve it in the checkout root")
		}
		if !errors.Is(err, exec.ErrDot) {
			t.Fatalf("error = %v, want exec.ErrDot wrapped: the refusal has to be the relative-PATH rule, not an unrelated failure", err)
		}
		if _, statErr := os.Stat(ran); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("the checkout-local gh ran (%v): a call the launcher cannot stop was started", statErr)
		}
	})
	t.Run("an explicit path still runs", func(t *testing.T) {
		c := GHClient{GH: gh, GroupFD: int(channel.Fd())}
		out, err := c.run(context.Background(), "api", "graphql")
		if err != nil {
			t.Fatalf("run with an explicit gh path = %v, want the fake's answer: a configured helper must still run", err)
		}
		if string(out) != `{"data":{}}` {
			t.Fatalf("run = %q, want the fake's answer", out)
		}
		if _, err := os.Stat(ran); err != nil {
			t.Fatalf("the explicitly named gh did not run: %v", err)
		}
	})
}

// TestGHGateFailsClosedWhenTheGroupCannotBePublished pins that a call whose
// group cannot be published is never released.
//
// The launcher names a descriptor because it needs the group of the call it may
// have to stop. A descriptor that refuses the write leaves it with no handle, so
// releasing the gate anyway would issue a request nothing can stop -- the hole
// the gate exists to close. The call must end here, with `gh` unexecuted.
//
// The unwritable descriptor is a file opened read-only rather than a number this
// process never opened: a closed number can be reused by the gate's own pipe
// between the two statements, which would make the case pass or fail on fd
// bookkeeping instead of on the rule.
func TestGHGateFailsClosedWhenTheGroupCannotBePublished(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ran := filepath.Join(dir, "gh-ran")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
: > `+shellquote.Literal(ran)+`
printf '{"data":{}}'
`)
	// The file has to exist to be opened read-only.
	if err := os.WriteFile(filepath.Join(dir, "not-a-channel"), nil, 0o600); err != nil {
		t.Fatalf("create the read-only handle: %v", err)
	}
	readOnly, err := os.Open(filepath.Join(dir, "not-a-channel"))
	if err != nil {
		t.Fatalf("open the read-only handle: %v", err)
	}
	t.Cleanup(func() { _ = readOnly.Close() })
	c := GHClient{GH: gh, GroupFD: int(readOnly.Fd())}
	out, err := c.run(context.Background(), "api", "graphql")
	if err == nil {
		t.Fatalf("run = %q, want an error: the call's group could not be published and it was released anyway", out)
	}
	if !errors.Is(err, ErrGroupPublish) {
		t.Fatalf("error = %v, want ErrGroupPublish: the run has to know the call was never started, or it will read the queue back for work this invocation never asked for", err)
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("error = %v, also reads as an unknown outcome: nothing was sent, so there is nothing to reconcile", err)
	}
	if _, statErr := os.Stat(ran); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the fake gh ran (%v): the gate was released for a call whose group the launcher could not be given", statErr)
	}
}

// closedChannelProbeEnv marks the subprocess
// TestGHRefusesAClosedChannelBeforeTheGateOpens starts to arrange a descriptor
// table with the launcher's closed channel below a free number.
const closedChannelProbeEnv = "EVENER_MERGEQ_TEST_CLOSED_CHANNEL_PROBE"

// TestGHRefusesAClosedChannelBeforeTheGateOpens pins the ordering that makes a
// closed channel a refusal rather than a released call.
//
// The gate needs a pipe, and os.Pipe() allocates the lowest free descriptor
// numbers. A channel the launcher named and then closed is such a number, so
// opening the gate first let the gate's own write end take it. The publication
// then wrote the group record into the gate pipe -- which is the byte that
// releases `sh` into `gh` -- and the call ran with the launcher holding no group
// to stop. Asking the descriptor whether it is open and writable before the pipe
// exists is what closes that window.
//
// The arrangement is exact, not incidental: the channel's number must be the
// WRITE end's, so the case frees a lower number as well and measures the layout
// before the call. A channel number that the pipe's read end took would fail the
// write with EBADF and take the refusal path for a reason this case is not
// about.
//
// It runs in a subprocess so the descriptor table it arranges is its own: the
// borrowed-descriptor wrappers are retained by number for the life of the
// process, and a case that planted one at a number the parallel cases also use
// would hand them a wrapper for a closed descriptor.
func TestGHRefusesAClosedChannelBeforeTheGateOpens(t *testing.T) {
	if os.Getenv(closedChannelProbeEnv) == "1" {
		runClosedChannelProbe(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGHRefusesAClosedChannelBeforeTheGateOpens$")
	cmd.Env = append(os.Environ(), closedChannelProbeEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the closed-channel probe subprocess failed: %v\n%s", err, out)
	}
}

// runClosedChannelProbe is the subprocess half: it arranges the descriptor table,
// measures it, and then asks the client for a call on the closed channel.
func runClosedChannelProbe(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "gh-ran")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/usr/bin/env bash
: > `+shellquote.Literal(ran)+`
printf '{"data":{}}'
`)
	// A lower number freed alongside the channel's is what makes the gate's pipe
	// give the channel's number to its SECOND end. os.Pipe() hands out the lowest
	// free number first, so with only the channel free the read end takes it.
	lowR, lowW, err := os.Pipe()
	if err != nil {
		t.Fatalf("open the lower descriptor: %v", err)
	}
	defer func() { _ = lowW.Close() }()
	channel := channelFile(t, dir)
	closedFD := int(channel.Fd())
	if int(lowR.Fd()) >= closedFD {
		t.Fatalf("the lower descriptor is %d and the channel is %d, so this case cannot put a lower number in front of the channel's", lowR.Fd(), closedFD)
	}
	if err := lowR.Close(); err != nil {
		t.Fatalf("free the lower descriptor: %v", err)
	}
	if err := channel.Close(); err != nil {
		t.Fatalf("close the channel: %v", err)
	}
	// The premise, measured: a pipe opened now gives its write end the channel's
	// number. The client's gate is the same call a few statements later, and
	// nothing in between opens a descriptor.
	probeR, probeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("open the reuse probe: %v", err)
	}
	reused := int(probeW.Fd()) == closedFD
	_ = probeR.Close()
	_ = probeW.Close()
	if !reused {
		t.Fatalf("os.Pipe() did not give its write end the closed channel's number %d, so this host cannot show the reuse this case is about", closedFD)
	}
	c := GHClient{GH: gh, GroupFD: closedFD}
	out, err := c.run(context.Background(), "api", "graphql")
	if err == nil {
		t.Fatalf("run = %q, want ErrGroupPublish: a closed channel is not a handle, and the call must not be issued without one", out)
	}
	if !errors.Is(err, ErrGroupPublish) {
		t.Fatalf("error = %v, want ErrGroupPublish: the run has to know the call was never started", err)
	}
	if _, statErr := os.Stat(ran); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the fake gh ran (%v): the group record was written into the gate pipe, which released the call with no group published", statErr)
	}
}

// TestGHGroupFDComesFromTheEnvironmentWithValidation pins how the launcher's
// channel number is read.
//
// It is configuration, so it is validated rather than trusted: 0, 1 and 2 are the
// standard streams, and publishing a group id to one of them would corrupt a
// caller's output. A value that is not a number names no channel either, which
// leaves the call ungated rather than gated on a descriptor nobody holds.
func TestGHGroupFDComesFromTheEnvironmentWithValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		want int
	}{
		{name: "the launcher's own channel", env: "3", want: 3},
		{name: "a higher descriptor", env: "12", want: 12},
		{name: "unset", env: "", want: 0},
		{name: "not a number", env: "three", want: 0},
		{name: "standard input", env: "0", want: 0},
		{name: "standard output", env: "1", want: 0},
		{name: "standard error", env: "2", want: 0},
		{name: "negative", env: "-3", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ghGroupFDEnv, tc.env)
			t.Setenv(ghGroupFileEnv, "")
			if got := (GHClient{}).groupFD(); got != tc.want {
				t.Fatalf("groupFD() = %d for %q, want %d", got, tc.env, tc.want)
			}
		})
	}
}

// channelProbeEnv marks the subprocess TestGHCallDoesNotInheritTheLaunchersChannel
// starts to hold the launcher's channel on descriptor 3.
const channelProbeEnv = "EVENER_MERGEQ_TEST_CHANNEL_PROBE"

// channelProbeDirEnv names the directory that subprocess runs its probe in.
const channelProbeDirEnv = "EVENER_MERGEQ_TEST_CHANNEL_PROBE_DIR"

// TestGHCallDoesNotInheritTheLaunchersChannel pins that `gh` cannot see the
// descriptor the helper publishes on.
//
// os/exec gives a child the three standard descriptors plus the ones named in
// ExtraFiles, so the gate's read end is FD 3 in the child and the launcher's own
// FD 3 is not inherited at all. Without that rule the launcher's channel would
// land in `gh` at 3, and a `gh` wrapper that wrote to it could publish a group id
// of its own choosing -- the injection the descriptor form exists to prevent.
//
// The probe runs in a subprocess of this test binary, with the channel as that
// subprocess's descriptor 3 exactly as ExtraFiles delivers it. It is not
// run against this process's own FD 3: replacing a descriptor in the test
// runner mutates a shared table, and /proc/self/fd does not exist on macOS, so
// the observation belongs where the descriptor is planted.
//
// The probe is paired with a positive control: the same fake `gh` started with
// the channel handed to it directly reports OPEN. Without that half a probe that
// never opens anything would agree with a call that does not leak, and prove
// nothing.
func TestGHCallDoesNotInheritTheLaunchersChannel(t *testing.T) {
	if os.Getenv(channelProbeEnv) == "1" {
		runChannelInheritanceProbe(t)
		return
	}
	dir := t.TempDir()
	channel := channelRegularFile(t, dir)
	// ExtraFiles is positionally FD 3 in the child, and it is the same open file
	// description, so the child's publication lands in this file.
	cmd := exec.Command(os.Args[0], "-test.run=^TestGHCallDoesNotInheritTheLaunchersChannel$", "-test.v")
	cmd.Env = append(os.Environ(), channelProbeEnv+"=1", channelProbeDirEnv+"="+dir)
	cmd.ExtraFiles = []*os.File{channel}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the descriptor probe subprocess failed: %v\n%s", err, out)
	}
}

// runChannelInheritanceProbe is the subprocess half: it holds the channel on
// descriptor 3 and asks the same fake `gh` what it sees there, once through the
// client's gated call and once as a direct child that does inherit it.
func runChannelInheritanceProbe(t *testing.T) {
	dir := os.Getenv(channelProbeDirEnv)
	if dir == "" {
		t.Fatal("the probe subprocess was started without a probe directory")
	}
	// The probe is a write attempt, not a stat: a descriptor that is open for
	// writing is what would let a wrapper inject a group id. The shebang is
	// absolute so the fake does not depend on the PATH this binary was handed.
	seen := filepath.Join(dir, "fd3")
	gh := filepath.Join(dir, "gh")
	writeExecutable(t, gh, `#!/bin/bash
if ( : >&3 ) 2>/dev/null; then printf 'open' > `+shellquote.Literal(seen)+`; else printf 'closed' > `+shellquote.Literal(seen)+`; fi
printf '{"data":{}}'
`)
	// Each run starts from no answer, so the file read below is that run's.
	clearProbe := func() {
		t.Helper()
		if err := os.Remove(seen); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("clear the probe's answer: %v", err)
		}
	}
	probeView := func() string {
		t.Helper()
		body, err := os.ReadFile(seen)
		if err != nil {
			t.Fatalf("read the fake's view of descriptor 3: %v", err)
		}
		return string(body)
	}
	// The control: the channel is this process's descriptor 3, handed to the fake
	// as its own descriptor 3. The probe must report OPEN, or it cannot tell an
	// inherited channel from a closed one.
	control := exec.Command(gh)
	// A private copy, so no finalizer on a wrapper for descriptor 3 can close the
	// channel this process still has to publish on.
	inheritedFD, err := syscall.Dup(3)
	if err != nil {
		t.Fatalf("copy the inherited channel descriptor: %v", err)
	}
	// Kept out of every child but the one it is meant for: os/exec clears this
	// flag for a file it is handed through ExtraFiles and leaves it set
	// everywhere else.
	syscall.CloseOnExec(inheritedFD)
	inherited := os.NewFile(uintptr(inheritedFD), "inherited-channel")
	control.ExtraFiles = []*os.File{inherited}
	clearProbe()
	if out, err := control.CombinedOutput(); err != nil {
		t.Fatalf("run the positive control: %v\n%s", err, out)
	}
	if got := probeView(); got != "open" {
		t.Fatalf("the probe reported descriptor 3 %q for a child that inherited the channel, so it cannot show that a call does not inherit it", got)
	}
	if err := inherited.Close(); err != nil {
		t.Fatalf("close the channel copy: %v", err)
	}
	// The case: the client's gated call. It publishes on this process's
	// descriptor 3 and releases the gate, so the fake sees exactly what a real
	// `gh` would.
	c := GHClient{GH: gh, GroupFD: 3}
	clearProbe()
	out, err := c.run(context.Background(), "api", "graphql")
	if err != nil {
		t.Fatalf("run = %v", err)
	}
	if string(out) != `{"data":{}}` {
		t.Fatalf("run = %q, want the fake's answer", out)
	}
	if got := probeView(); got != "closed" {
		t.Fatalf("gh saw descriptor 3 %q: the launcher's channel must not be inherited by the call", got)
	}
}
