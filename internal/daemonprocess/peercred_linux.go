package daemonprocess

import "golang.org/x/sys/unix"

// peerUID reads the uid of the process on the other end of the Unix socket fd,
// recorded when that process created its listener (SO_PEERCRED).
func peerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, err
	}
	return int(cred.Uid), nil
}
