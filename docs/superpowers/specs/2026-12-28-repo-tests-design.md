# Repository tests

Keep the top level easy to scan. Put the repository-wide Go suite in
`test/repo/` and package-specific tests beside their code. Explain the
choice and the focused command in the developer guide.

## Approaches

Keep the repository tests in one package: they share fixtures and a single
`TestMain`. Splitting them by script or workflow would scatter those helpers.
Changing directories once before `m.Run` preserves each script's working
context without rewriting every path.

## Contract

`go test ./test/repo` runs the same tests that `go test .` ran. Recursive
discovery, the dedicated normal and race jobs, whole-tree change selection,
and the CPU and wall budgets stay intact. Leave the root free of test files.
