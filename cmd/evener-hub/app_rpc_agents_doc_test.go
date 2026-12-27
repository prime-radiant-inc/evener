package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
)

func TestHubRPCAgentsDocGetReportsAMissingFile(t *testing.T) {
	root := t.TempDir()
	hub := newHubRPCTestServer(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	var got appwire.AgentsDocResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	want := appwire.AgentsDocResponse{Path: filepath.Join(root, "AGENTS.md")}
	if got != want {
		t.Fatalf("get = %+v, want %+v", got, want)
	}
}

func TestHubRPCAgentsDocGetReadsAnExistingFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	var got appwire.AgentsDocResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	want := appwire.AgentsDocResponse{Path: filepath.Join(root, "AGENTS.md"), Exists: true, Content: "# mine\n"}
	if got != want {
		t.Fatalf("get = %+v, want %+v", got, want)
	}
}

// A blank file is Exists=true with its actual content. agent.LoadUserDoc
// treats a whitespace-only AGENTS.md as absent, but that is a judgement about
// what is worth putting in a prompt: the editor edits the file on disk, and
// telling it the file is missing would make "clear the box and save" look
// like it never happened.
func TestHubRPCAgentsDocGetReportsABlankFileAsExisting(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	var got appwire.AgentsDocResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	want := appwire.AgentsDocResponse{Path: filepath.Join(root, "AGENTS.md"), Exists: true, Content: "  \n"}
	if got != want {
		t.Fatalf("get = %+v, want %+v", got, want)
	}
}

func TestHubRPCAgentsDocGetReportsFileState(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(*testing.T, string)
		exists  bool
		content string
	}{
		{
			name:    "missing file reports no document",
			setup:   func(*testing.T, string) {},
			exists:  false,
			content: "",
		},
		{
			name: "existing file returns its content",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# mine\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			exists:  true,
			content: "# mine\n",
		},
		{
			// A blank file is Exists=true with its actual content. agent.LoadUserDoc
			// treats a whitespace-only AGENTS.md as absent, but that is a judgement about
			// what is worth putting in a prompt: the editor edits the file on disk, and
			// telling it the file is missing would make "clear the box and save" look
			// like it never happened.
			name: "blank file is reported as existing",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("  \n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			exists:  true,
			content: "  \n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			hub := newHubRPCTestServer(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)

			var got appwire.AgentsDocResponse
			if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &got); err != nil {
				t.Fatalf("get: %v", err)
			}
			want := appwire.AgentsDocResponse{Path: filepath.Join(root, "AGENTS.md"), Exists: tc.exists, Content: tc.content}
			if got != want {
				t.Fatalf("get = %+v, want %+v", got, want)
			}
		})
	}
}

// A save through the handler broadcasts exactly once: the store's OnCommitted
// port is the only path, so the handler's former manual broadcast cannot double
// it. Every subscriber sees one notification, and no second one trails it.
func TestHubRPCAgentsDocSetWritesVerbatimAndBroadcasts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "evener") // the config root itself may not exist yet
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}

	const content = "  leading space, no trailing newline"
	var result appwire.AgentsDocResponse
	if err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: content}, &result); err != nil {
		t.Fatalf("set: %v", err)
	}
	want := appwire.AgentsDocResponse{Path: filepath.Join(root, "AGENTS.md"), Exists: true, Content: content}
	if result != want {
		t.Fatalf("set = %+v, want %+v", result, want)
	}

	onDisk, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(onDisk) != content {
		t.Fatalf("on disk = %q, want the content byte for byte", onDisk)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(root, "AGENTS.md"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("mode = %o, want 0644", info.Mode().Perm())
		}
	}
	requireNoAgentsDocTempFiles(t, root)

	for _, client := range []*appwire.Client{clientA, clientB} {
		notification := receiveNotification[appwire.AgentsDocResponse](t, client, appwire.NotifyEvenerSettingsAgentsDocChanged, "the agentsDoc")
		if notification != want {
			t.Fatalf("notification = %+v, want %+v", notification, want)
		}
	}
	requireNothingDelivered(t, web.appRPC, clientA, clientB)
}

func TestHubRPCAgentsDocSetReplacesThePreviousContent(t *testing.T) {
	root := t.TempDir()
	hub := newHubRPCTestServer(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	for _, content := range []string{"first\n", "second\n", ""} {
		var result appwire.AgentsDocResponse
		if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: content}, &result); err != nil {
			t.Fatalf("set %q: %v", content, err)
		}
		onDisk, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
		if err != nil {
			t.Fatal(err)
		}
		if string(onDisk) != content {
			t.Fatalf("on disk = %q after set %q", onDisk, content)
		}
		receiveNotification[appwire.AgentsDocResponse](t, client, appwire.NotifyEvenerSettingsAgentsDocChanged, "the agentsDoc")
	}
}

// A save through the handler broadcasts exactly once: the store's OnCommitted
// port is the only path, so the handler's former manual broadcast cannot double
// it. Every subscriber sees one notification, and no second one trails it.
func TestHubRPCAgentsDocSetBroadcastsExactlyOnce(t *testing.T) {
	root := filepath.Join(t.TempDir(), "evener")
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}

	const content = "saved once"
	var result appwire.AgentsDocResponse
	if err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: content}, &result); err != nil {
		t.Fatalf("set: %v", err)
	}
	want := appwire.AgentsDocResponse{Path: filepath.Join(root, "AGENTS.md"), Exists: true, Content: content}
	for _, client := range []*appwire.Client{clientA, clientB} {
		if got := receiveNotification[appwire.AgentsDocResponse](t, client, appwire.NotifyEvenerSettingsAgentsDocChanged, "the agentsDoc"); got != want {
			t.Fatalf("notification = %+v, want %+v", got, want)
		}
	}
	requireNothingDelivered(t, web.appRPC, clientA, clientB)
}

// TestAgentsDocStoreSerializesSaveThroughItsCommit pins the lock boundary that
// keeps broadcast order equal to write order: while the first save's commit
// callback is running, a second save must not land its file or run its own
// callback. Otherwise the first save's older content could be broadcast after
// the second's, leaving every client on content the file does not hold.
func TestAgentsDocStoreSerializesSaveThroughItsCommit(t *testing.T) {
	path := agentsDocPath(t.TempDir())
	store := newAgentsDocStore(path)
	var calls atomic.Int32
	order := make(chan string, 2)
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	defer release()
	store.OnCommitted(func(resp appwire.AgentsDocResponse) {
		first := calls.Add(1) == 1
		order <- resp.Content
		if first {
			<-releaseFirst
		}
	})

	type saveResult struct {
		resp appwire.AgentsDocResponse
		err  error
	}
	firstDone := make(chan saveResult, 1)
	go func() {
		resp, err := store.Set("first")
		firstDone <- saveResult{resp: resp, err: err}
	}()
	if got := <-order; got != "first" {
		t.Fatalf("first commit content = %q, want first", got)
	}
	// The first commit callback is still running, so the lock every save takes
	// must still be held. No other save has started, so only the first can hold it.
	if store.mu.TryLock() {
		store.mu.Unlock()
		t.Fatal("the store released its lock while the first commit was still running")
	}
	secondDone := make(chan saveResult, 1)
	go func() {
		resp, err := store.Set("second")
		secondDone <- saveResult{resp: resp, err: err}
	}()
	release()
	first := <-firstDone
	second := <-secondDone
	if first.err != nil || second.err != nil {
		t.Fatalf("saves failed: first=%v second=%v", first.err, second.err)
	}
	if got := <-order; got != "second" {
		t.Fatalf("second commit content = %q, want second", got)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved file: %v", err)
	}
	if string(onDisk) != second.resp.Content {
		t.Fatalf("file = %q, final save = %q, want the last save's content", onDisk, second.resp.Content)
	}
}

// TestHubRPCAgentsDocConcurrentSavesLeaveTheFinalNotificationMatchingTheFile
// drives simultaneous saves through the handler and checks the invariant the
// lock boundary protects: the last notification a subscriber receives names the
// content the file holds.
func TestHubRPCAgentsDocConcurrentSavesLeaveTheFinalNotificationMatchingTheFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "evener")
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	observer := dialHubRPC(t, hub)
	defer observer.Close()
	mustInitializeHubClient(t, observer)

	const saves = 6
	clients := make([]*appwire.Client, saves)
	for i := range clients {
		clients[i] = dialHubRPC(t, hub)
		mustInitializeHubClient(t, clients[i])
	}
	t.Cleanup(func() {
		for _, client := range clients {
			client.Close()
		}
	})
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, saves)
	for i, client := range clients {
		wg.Go(func() {
			<-start
			var resp appwire.AgentsDocResponse
			err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet,
				appwire.AgentsDocSetParams{Content: fmt.Sprintf("save-%d", i)}, &resp)
			if err != nil {
				errs <- err
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent set: %v", err)
	}

	onDisk, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read saved file: %v", err)
	}
	var last appwire.AgentsDocResponse
	for range saves {
		last = receiveNotification[appwire.AgentsDocResponse](t, observer, appwire.NotifyEvenerSettingsAgentsDocChanged, "the agentsDoc")
	}
	requireNothingDelivered(t, web.appRPC, observer)
	if last.Content != string(onDisk) {
		t.Fatalf("final notification = %q, file = %q, want the last notification to name the file's content", last.Content, onDisk)
	}
}

// A re-read that fails after the rename is a step after the write that
// applied, so the requester must see the failure: swallowing it and returning
// a fabricated success told the caller nothing went wrong. The write is still
// a change every other client needs to hear about, so the broadcast carries
// the content that landed - the byte-for-byte contract means that is what the
// file holds. A long symlink chain makes the read back fail for real: the save
// resolves the chain through filepath.EvalSymlinks and lands on the file at
// the end of it, and the read back walks the same chain through the kernel,
// which gives up long before EvalSymlinks does (see linkChainBeyondTheKernel).
func TestHubRPCAgentsDocSetSurfacesTheFailureWhenTheReadBackFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on Windows")
	}
	base := t.TempDir()
	root := filepath.Join(base, "root")
	realDir := filepath.Join(base, "real")
	for _, dir := range []string{root, realDir} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realFile := filepath.Join(realDir, "AGENTS.md")
	if err := os.WriteFile(realFile, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := agentsDocPath(root)
	linkChainBeyondTheKernel(t, path, realFile)
	hub := newHubRPCTestServer(t, hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root})
	defer hub.Close()
	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, client := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, client)
	}

	const content = "saved even though the read back cannot see it\n"
	var result appwire.AgentsDocResponse
	err := clientA.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: content}, &result)
	if err == nil {
		t.Fatal("set with a failed read back returned no error")
	}

	// The write applied, so every client - the requester included - still
	// hears the canonical content.
	want := appwire.AgentsDocResponse{Path: path, Exists: true, Content: content}
	for _, client := range []*appwire.Client{clientA, clientB} {
		if notification := receiveNotification[appwire.AgentsDocResponse](t, client, appwire.NotifyEvenerSettingsAgentsDocChanged, "the agentsDoc"); notification != want {
			t.Fatalf("notification = %+v, want %+v", notification, want)
		}
	}

	// Guards the premise: unless the read back is genuinely denied this test
	// proves nothing.
	if _, err := os.ReadFile(path); err == nil {
		t.Fatal("the read back was never actually denied")
	}
	onDisk, err := os.ReadFile(realFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != content {
		t.Fatalf("on disk = %q, want the content the save reported", onDisk)
	}
}

// linkChainBeyondTheKernel points head at target through more symlinks than
// the kernel will follow - Linux stops at 40 hops and macOS at 32, while
// filepath.EvalSymlinks walks up to 255 of them in userspace. A path built
// this way is one writeAgentsDoc can resolve and os.ReadFile cannot.
func linkChainBeyondTheKernel(t *testing.T, head, target string) {
	t.Helper()
	hops := t.TempDir()
	next := target
	for i := range 44 {
		hop := filepath.Join(hops, fmt.Sprintf("hop%02d", i))
		if err := os.Symlink(next, hop); err != nil {
			t.Fatal(err)
		}
		next = hop
	}
	if err := os.Symlink(next, head); err != nil {
		t.Fatal(err)
	}
}

func TestWriteAgentsDocFailureLeavesThePreviousFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on a directory the process cannot write")
	}
	testperm.RequireUnwritableDirEnforced(t)
	root := t.TempDir()
	path := agentsDocPath(root)
	if err := os.WriteFile(path, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })

	if err := writeAgentsDoc(path, "new"); err == nil {
		t.Fatal("expected the write to fail in a read-only directory")
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != "keep me\n" {
		t.Fatalf("a failed write changed the file: %q", onDisk)
	}
}

// A save that dies partway must not leave a temp file sitting in the user's
// config root. Nothing can occupy the temp path itself any more, so the
// portable way to fail after the temp file exists is a directory where
// AGENTS.md goes: the content lands, the rename cannot.
func TestWriteAgentsDocFailureRemovesTheTempFile(t *testing.T) {
	root := t.TempDir()
	path := agentsDocPath(root)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}

	err := writeAgentsDoc(path, "new")
	if err == nil {
		t.Fatal("expected the save to fail with a directory where AGENTS.md goes")
	}
	if step, ok := errors.AsType[*agentsDocStepError](err); !ok || step.step != "rename" {
		t.Fatalf("err = %v, want the failure to come from the rename step", err)
	}
	requireNoAgentsDocTempFiles(t, root)
}

// A stale AGENTS.md.tmp - an older evener's leftover, or a symlink planted
// where one used to sit - is no longer part of a save at all: the temp file
// is created exclusively under a name of its own, so the link is neither
// written through nor renamed into place.
func TestWriteAgentsDocIgnoresAStaleTempSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on Windows")
	}
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.WriteFile(elsewhere, []byte("not yours\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := agentsDocPath(root)
	stale := path + ".tmp"
	if err := os.Symlink(elsewhere, stale); err != nil {
		t.Fatal(err)
	}

	if err := writeAgentsDoc(path, "mine\n"); err != nil {
		t.Fatalf("writeAgentsDoc: %v", err)
	}

	untouched, err := os.ReadFile(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	if string(untouched) != "not yours\n" {
		t.Fatalf("the save wrote through the stale link: %q", untouched)
	}
	info, err := os.Lstat(stale)
	if err != nil {
		t.Fatalf("the stale link did not survive the save: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("mode = %v, want the stale link left as it was", info.Mode())
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != "mine\n" {
		t.Fatalf("on disk = %q, want the saved content", onDisk)
	}
}

// requireNoAgentsDocTempFiles asserts that no temp file writeAgentsDoc could
// have created survives in dir.
func requireNoAgentsDocTempFiles(t *testing.T, dir string) {
	t.Helper()
	leftovers, err := filepath.Glob(filepath.Join(dir, ".AGENTS.md-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temp files survived: %v", leftovers)
	}
}

// A dotfiles-managed ~/.config keeps AGENTS.md as a symlink into the dotfiles
// repo. Renaming over the link would replace it with a regular file and take
// the dotfiles copy out of the loop without saying so, so the save follows it.
func TestWriteAgentsDocFollowsASymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on Windows")
	}
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	root := filepath.Join(base, "root")
	for _, dir := range []string{realDir, root} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realFile := filepath.Join(realDir, "AGENTS.md")
	if err := os.WriteFile(realFile, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := agentsDocPath(root)
	if err := os.Symlink(realFile, link); err != nil {
		t.Fatal(err)
	}

	if err := writeAgentsDoc(link, "new"); err != nil {
		t.Fatalf("writeAgentsDoc: %v", err)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("mode = %v, want the symlink itself to survive the save", info.Mode())
	}
	onDisk, err := os.ReadFile(realFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != "new" {
		t.Fatalf("linked file = %q, want the saved content", onDisk)
	}
	requireNoAgentsDocTempFiles(t, root)
	requireNoAgentsDocTempFiles(t, realDir)
}

// A link with no target has nothing to follow: EvalSymlinks fails and the
// ordinary temp-and-rename applies, so the save lands as a regular file where
// the broken link was.
func TestWriteAgentsDocDanglingSymlinkIsReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on Windows")
	}
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	link := agentsDocPath(root)
	if err := os.Symlink(filepath.Join(base, "gone", "AGENTS.md"), link); err != nil {
		t.Fatal(err)
	}

	if err := writeAgentsDoc(link, "new"); err != nil {
		t.Fatalf("writeAgentsDoc: %v", err)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("mode = %v, want a regular file where the broken link was", info.Mode())
	}
	onDisk, err := os.ReadFile(link)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != "new" {
		t.Fatalf("on disk = %q, want the saved content", onDisk)
	}
}

// A link that exists but cannot be resolved - a loop here, a permission error
// on an intermediate directory in the field - is not a missing file, and
// renaming over it would sever exactly the dotfiles link the symlink rule
// exists to keep. The save refuses and leaves the link alone.
func TestWriteAgentsDocRefusesAnUnresolvableSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is privileged on Windows")
	}
	root := t.TempDir()
	path := agentsDocPath(root)
	other := path + ".other"
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, other); err != nil {
		t.Fatal(err)
	}

	err := writeAgentsDoc(path, "new")
	if err == nil {
		t.Fatal("expected the save to fail on a symlink it cannot resolve")
	}
	if step, ok := errors.AsType[*agentsDocStepError](err); !ok || step.step != "resolve" {
		t.Fatalf("err = %v, want the failure to come from the resolve step", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("the link did not survive the refused save: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("mode = %v, want the symlink itself left as it was", info.Mode())
	}
	requireNoAgentsDocTempFiles(t, root)
}

func receiveAgentsDocChanged(t *testing.T, client *appwire.Client) appwire.AgentsDocResponse {
	t.Helper()
	select {
	case notification := <-client.Notifications():
		if notification.Method != appwire.NotifyEvenerSettingsAgentsDocChanged {
			t.Fatalf("notification method = %q, want %q", notification.Method, appwire.NotifyEvenerSettingsAgentsDocChanged)
		}
		var params appwire.AgentsDocResponse
		if err := json.Unmarshal(notification.Params, &params); err != nil {
			t.Fatalf("decode notification: %v", err)
		}
		return params
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the agentsDoc notification")
		return appwire.AgentsDocResponse{}
	}
}

// Settings edits the hub's AGENTS.md and the sessions the hub spawns have to
// read that same file. Both come from one expression over the hub's config
// root; this pins them together so neither can move on its own.
func TestThreadStartHandsSpawnedSessionsThePathSettingsEdits(t *testing.T) {
	spawner := &recordingSpawner{}
	root := t.TempDir()
	cfg := hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root, PluginRoot: t.TempDir(), Spawner: spawner}

	if _, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
		CWD:   t.TempDir(),
		Model: "openai/gpt-5",
	}); err != nil {
		t.Fatalf("ThreadStart: %v", err)
	}
	spawns := spawner.Spawns()
	if len(spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(spawns))
	}

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	var settings appwire.AgentsDocResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &settings); err != nil {
		t.Fatalf("get: %v", err)
	}

	if spawns[0].AgentsDocPath != settings.Path {
		t.Fatalf("spawn AgentsDocPath = %q, want the file Settings edits %q", spawns[0].AgentsDocPath, settings.Path)
	}
	args := buildSpawnArgs(spawns[0])
	if !slicesContainOrderedFlag(args, "--agents-doc", settings.Path) {
		t.Fatalf("spawn args = %v, want --agents-doc %q", args, settings.Path)
	}
}

// The hub's own path derivation has to be as strict as the daemon's
// (agent.personalDocPath): a root that resolves to nothing yields no path at
// all.
func TestHubAgentsDocPath_RefusesAnUnresolvableRoot(t *testing.T) {
	t.Setenv("HOME", "home") // relative: names no home
	t.Setenv("XDG_CONFIG_HOME", "")

	if got := hubAgentsDocPath(hubcore.WebConfig{}); got != "" {
		t.Fatalf("hubAgentsDocPath = %q, want no path when no user config root resolves", got)
	}
	root := t.TempDir()
	if got := hubAgentsDocPath(hubcore.WebConfig{LaunchConfigRoot: root}); got != "" {
		t.Fatalf("hubAgentsDocPath = %q, want no path: the launch root never stands in for the user root", got)
	}
	want := filepath.Join(root, "AGENTS.md")
	if got := hubAgentsDocPath(hubcore.WebConfig{LaunchConfigRoot: root, UserConfigRoot: root}); got != want {
		t.Fatalf("hubAgentsDocPath = %q, want %q", got, want)
	}
}

// EVENER_LAUNCH_CONFIG_ROOT="" only suppresses the user launch layer
// (launch.toml). The personal AGENTS.md is not a launch layer: Settings must
// still edit it, and the handlers must resolve it rather than refuse.
func TestHubAgentsDocPathIgnoresNoLaunchConfigUserLayer(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	want := filepath.Join(configHome, "evener", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, []byte("# mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{NoLaunchConfigUserLayer: true}

	if got := hubAgentsDocPath(cfg); got != want {
		t.Fatalf("hubAgentsDocPath = %q, want the personal doc %q", got, want)
	}
	// Control: the launch settings themselves still apply no user layer.
	if got := hubLaunchConfigRoot(cfg); got != "" {
		t.Fatalf("hubLaunchConfigRoot = %q, want no user launch layer", got)
	}

	hub, _ := startHubRPCTestServer(t, hubcore.WebConfig{
		NoLaunchConfigUserLayer: true,
		HubStateRoot:            t.TempDir(),
		PluginRoot:              t.TempDir(),
		CredsStore:              newTestCredentialsStore(t),
	})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	var got appwire.AgentsDocResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if wantGet := (appwire.AgentsDocResponse{Path: want, Exists: true, Content: "# mine\n"}); got != wantGet {
		t.Fatalf("get = %+v, want %+v", got, wantGet)
	}

	const content = "saved with no user launch layer\n"
	var saved appwire.AgentsDocResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: content}, &saved); err != nil {
		t.Fatalf("set: %v", err)
	}
	if wantSaved := (appwire.AgentsDocResponse{Path: want, Exists: true, Content: content}); saved != wantSaved {
		t.Fatalf("set = %+v, want %+v", saved, wantSaved)
	}
	onDisk, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(onDisk) != content {
		t.Fatalf("on disk = %q, want the saved content", onDisk)
	}
}

// Without a path there is no file to serve, and the handlers must say so
// rather than fall back to a repository-relative AGENTS.md.
func TestHubRPCAgentsDocRefusesWithoutAConfigRoot(t *testing.T) {
	t.Setenv("HOME", "home") // relative: names no home
	t.Setenv("XDG_CONFIG_HOME", "")
	// startHubRPCTestServer, not the fixture: this test is about there being
	// no launch config root at all, and the fixture would default one.
	hub, _ := startHubRPCTestServer(t, hubcore.WebConfig{
		HubStateRoot: t.TempDir(),
		PluginRoot:   t.TempDir(),
		CredsStore:   newTestCredentialsStore(t),
	})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	var got appwire.AgentsDocResponse
	err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &got)
	if err == nil || got.Path != "" {
		t.Fatalf("get = (%+v, %v), want a refusal for the unresolved user config root", got, err)
	}
	err = client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: "# mine\n"}, &got)
	if err == nil {
		t.Fatal("set = nil, want a refusal for the unresolved user config root")
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cwd, ".config", "evener", "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("stat of a working-directory AGENTS.md = %v, want it never created", err)
	}
}

// A spawn with nothing to point at hands the child no --agents-doc rather
// than a relative one; the daemon then resolves (or refuses) on its own.
func TestThreadStartOmitsTheAgentsDocFlagWithoutAConfigRoot(t *testing.T) {
	t.Setenv("HOME", "home") // relative: names no home
	t.Setenv("XDG_CONFIG_HOME", "")
	spawner := &recordingSpawner{}
	cfg := hubcore.WebConfig{PluginRoot: t.TempDir(), Spawner: spawner}

	if _, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
		CWD:   t.TempDir(),
		Model: "openai/gpt-5",
	}); err != nil {
		t.Fatalf("ThreadStart: %v", err)
	}
	spawns := spawner.Spawns()
	if len(spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(spawns))
	}
	if spawns[0].AgentsDocPath != "" {
		t.Fatalf("spawn AgentsDocPath = %q, want none when no user config root resolves", spawns[0].AgentsDocPath)
	}
	if args := buildSpawnArgs(spawns[0]); slices.Contains(args, "--agents-doc") {
		t.Fatalf("spawn args = %v, want no --agents-doc", args)
	}
}
