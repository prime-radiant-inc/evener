# Test ownership inventory

From the repository root, inspect one package under the current Go environment:

```sh
go run ./internal/devtool/testowners ./agent
go run ./internal/devtool/testowners -tags evenerfuzz ./agent
go run ./internal/devtool/testowners ./agent | jq '.[] | select(.scope == "single-file-candidate")'
```

The command prints one JSON array, sorted by directory-relative `file`. Each
`.go` file directly in the directory appears once, including untracked files.
`package`, `imports` and explicit `build` lines describe the source. Filename
suffixes also constrain builds. `external` marks active external test packages.
Empty optional fields are omitted.

`kind` is `production`, `test` (a function selected by Go's test main), `helper`
(other active `_test.go` files) or `excluded` (inactive in this build). For
active tests and helpers:

- `direct` maps local production files referenced anywhere in this file to
  `exported` or `private`. One unexported reference makes the entry private.
- `via_helpers` uses the same rule for references in other test declarations
  reached from this file. A production file may appear in both maps. `helpers`
  lists the other test files traversed, including files that also define tests.
- `scope` counts distinct production files across both maps:
  `no-local-production`, `single-file-candidate` or `multiple-files`.

Review candidates against the behavior, imports and shared fixtures before
moving code. The analysis stops at production declarations and package
boundaries. It cannot infer runtime dispatch, reflection or dependencies on
files read at runtime. It requires a type-checking package and reports an error
for active sources replaced during compilation, such as cgo inputs.
