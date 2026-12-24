package daemonprocess

import "golang.org/x/sys/unix"

// peerUID reads the effective uid of the process on the other end of the Unix
// socket fd, recorded at connect time (LOCAL_PEERCRED, the credential
// getpeereid reads).
func peerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, err
	}
	return int(cred.Uid), nil
}
