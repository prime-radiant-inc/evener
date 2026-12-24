import EvenerCore
import Foundation
import Glibc
import SimScheduler

// The client host for kind "ios". See dst/clients/PROTOCOL.md.

// Dictionary order follows the process's hash seed, which only a fresh
// process can fix.
if getenv("SWIFT_DETERMINISTIC_HASHING") == nil {
    setenv("SWIFT_DETERMINISTIC_HASHING", "1", 1)
    execv("/proc/self/exe", CommandLine.unsafeArgv)
    perror("exec")
    exit(1)
}
setenv("TZ", "UTC", 1)

sim_report_crashes()
SimExecutors.install()

// A host that was killed could not remove its folder.
let shared = "/dev/shm", mark = "evener-ios-host-"
for name in (try? FileManager.default.contentsOfDirectory(atPath: shared)) ?? [] where name.hasPrefix(mark) {
    if let owner = pid_t(name.dropFirst(mark.count)), kill(owner, 0) != 0, errno == ESRCH {
        try? FileManager.default.removeItem(atPath: "\(shared)/\(name)")
    }
}
let host = Host(folder: "\(shared)/\(mark)\(getpid())")
host.serve()
