# Execution support

`primeradiant.com/evener/execsupport` contains the shared low-level helpers
used by Evener's root, agent, auth, and LLM modules:

- `valueexpr` evaluates configuration value expressions and command-backed
  values. Cached command results distinguish explicit environments from the
  inherited process environment. When a variable occurs more than once,
  its last value controls the child process.
- `procgroup` manages platform process groups.
- `proclive` reports whether a pid names a live process (signal-0 probe;
  EPERM is liveness, and a non-positive pid is not a process).
- `orphanpipe` handles subprocess pipe-drain results, with test fixtures in
  `orphanpipe/orphanpipetest`.
- `shellquote` renders POSIX shell words.
- `fsatomic` publishes a file atomically and durably (temp file, fsync,
  rename, directory fsync), has a `WriteWithoutSync` variant for derived data a
  crash may lose (caches, indexes), creates directories whose names survive a
  crash (`MkdirAll`), and owns the one predicate for "this filesystem cannot
  sync" and the one directory sync.
- `componentlog` builds the component-tagged `*slog.Logger` daemons use for
  stderr diagnostics (`[component] message key=value ...`, one line per record).
- `tailbuf` keeps the last N bytes written to it (a bounded, concurrency-safe
  tail of child output) and reports whether older bytes were dropped.
- `syncio` wraps an io.Writer so concurrent writes from different goroutines
  serialize onto it instead of racing.

The module depends only on the standard library and `golang.org/x/sync`. It
does not import application packages, `agent`, `llm`, `envvars`, AppWire, or
the root module. Run its standalone tests with:

```sh
GOWORK=off go test ./...
```
