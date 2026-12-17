package sandbox

import "strings"

// codeWorkerSandboxExecPath hard-codes the macOS Seatbelt launcher path so a
// caller-supplied path can never redirect exec.
const codeWorkerSandboxExecPath = "/usr/bin/sandbox-exec"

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

	dyldSubpaths := strings.Join([]string{
		`  (subpath "/usr/lib")`,
		`  (subpath "/System/Library")`,
		`  (subpath "/System/Cryptexes/OS/System/Library/dyld")`,
		`  (subpath "/System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld")`,
		`  (subpath "/private/var/db/dyld")`,
	}, "\n")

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
		// CPU/memory/OS sysctl floor shared with SeatbeltPolicy via seatbelt_sysctl_floor.sbpl.
		strings.TrimSpace(seatbeltSysctlFloor),
		// Executable mapping for system libraries, dyld shared cache, and worker binary.
		strings.Join([]string{
			"(allow file-map-executable",
			dyldSubpaths,
			exeBlock + ")",
		}, "\n"),
		// Read-only system runtime, dyld shared cache, timezone data, and worker binary.
		// dyld reads the root directory itself during startup; without it dyld aborts
		// before main. The restricted Seatbelt defaults carry the same root grant.
		strings.Join([]string{
			"(allow file-read* file-test-existence",
			dyldSubpaths,
			`  (subpath "/private/var/db/timezone")`,
			`  (literal "/private/etc/localtime")`,
			`  (literal "/")`,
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
