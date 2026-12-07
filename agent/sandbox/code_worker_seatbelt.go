package sandbox

import "strings"

// codeWorkerSandboxExecPath hard-codes the macOS Seatbelt launcher path so a
// caller-supplied path can never redirect exec.
const codeWorkerSandboxExecPath = "/usr/bin/sandbox-exec"

// codeWorkerSeatbeltSysctlFloor reuses the exact sysctl-read allowlist from
// seatbelt_base.sbpl so the code worker inherits the same CPU/memory/OS floor
// without duplicating its entries.
var codeWorkerSeatbeltSysctlFloor = extractSeatbeltSysctlFloor(seatbeltBasePolicy)

// extractSeatbeltSysctlFloor extracts the balanced `(allow sysctl-read ...)`
// s-expression from the embedded base policy.
func extractSeatbeltSysctlFloor(base string) string {
	const needle = "(allow sysctl-read"
	start := strings.Index(base, needle)
	if start < 0 {
		panic("sandbox: seatbelt_base.sbpl missing sysctl-read floor")
	}
	depth := 0
	for i := start; i < len(base); i++ {
		switch base[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return base[start : i+1]
			}
		}
	}
	panic("sandbox: seatbelt_base.sbpl has unbalanced sysctl-read form")
}

// CodeWorkerSeatbeltPolicy builds the trimmed zero-FS, zero-network macOS
// Seatbelt profile and its -D parameters for running the code-worker binary at
// exePath. All executable paths travel exclusively via -D parameters (never
// interpolated into SBPL text).
func CodeWorkerSeatbeltPolicy(exePath string, canon Canonicalizer) (string, []DirParam) {
	if canon == nil {
		canon = identityCanon
	}
	ps := &paramSet{canon: canon}
	exeKeys := ps.defineRead("EXE", exePath)

	var exeLiterals strings.Builder
	for _, k := range exeKeys {
		exeLiterals.WriteString("  (literal (param ")
		exeLiterals.WriteString(quoteParam(k))
		exeLiterals.WriteString("))\n")
	}
	exeBlock := strings.TrimSuffix(exeLiterals.String(), "\n")

	sections := []string{
		"(version 1)",
		"(deny default)",
		// Single-process worker: allow initial exec and self signals/inspection only.
		"(allow process-exec)",
		"(allow signal (target self))",
		"(allow process-info* (target self))",
		// Minimal character-device floor for headless stdio workers.
		strings.Join([]string{
			"(allow file-write-data",
			"  (require-all",
			`    (path "/dev/null")`,
			"    (vnode-type CHARACTER-DEVICE)))",
			`(allow file-read* file-write* (literal "/dev/null"))`,
			`(allow file-read* file-write* (literal "/dev/zero"))`,
			`(allow file-read* (literal "/dev/random"))`,
			`(allow file-read* (literal "/dev/urandom"))`,
		}, "\n"),
		// CPU/memory/OS sysctl floor shared with seatbelt_base.sbpl.
		codeWorkerSeatbeltSysctlFloor,
		// Executable mapping for system libraries, dyld shared cache, and worker binary.
		strings.Join([]string{
			"(allow file-map-executable",
			`  (subpath "/usr/lib")`,
			`  (subpath "/System/Library")`,
			`  (subpath "/System/Cryptexes/OS/System/Library/dyld")`,
			`  (subpath "/System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld")`,
			`  (subpath "/private/var/db/dyld")`,
			exeBlock + ")",
		}, "\n"),
		// Read-only system runtime, dyld shared cache, timezone data, and worker binary.
		strings.Join([]string{
			"(allow file-read* file-test-existence",
			`  (subpath "/usr/lib")`,
			`  (subpath "/System/Library")`,
			`  (subpath "/System/Cryptexes/OS/System/Library/dyld")`,
			`  (subpath "/System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld")`,
			`  (subpath "/private/var/db/dyld")`,
			`  (subpath "/private/var/db/timezone")`,
			`  (literal "/private/etc/localtime")`,
			exeBlock + ")",
		}, "\n"),
		// Resolve top-level /etc and /var symlinks used by timezone lookup without exposing contents.
		strings.Join([]string{
			"(allow file-read-metadata file-test-existence",
			`  (literal "/etc")`,
			`  (literal "/var"))`,
		}, "\n"),
	}

	return strings.Join(sections, "\n\n") + "\n", ps.params
}
