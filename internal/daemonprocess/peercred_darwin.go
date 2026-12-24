package daemonprocess

import (
	"net"

	"golang.org/x/sys/unix"
)

// socketPeerUID reports the effective uid of the process on the other end of
// conn, as the kernel recorded it at connect time (LOCAL_PEERCRED, the
// credential getpeereid reads).
func socketPeerUID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Xucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return int(cred.Uid), nil
}
