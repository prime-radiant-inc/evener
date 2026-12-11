//go:build linux || darwin

package execenv

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func waitForStreamPipeClose(reader *os.File, delay time.Duration) (bool, bool, error) {
	return waitForStreamPipeCloseWithPoll(reader, delay, unix.Poll)
}

func waitForStreamPipeCloseWithPoll(
	reader *os.File,
	delay time.Duration,
	poll func([]unix.PollFd, int) (int, error),
) (bool, bool, error) {
	// Use SyscallConn().Control instead of reader.Fd(): os.File.Fd() switches
	// the descriptor to blocking mode and detaches it from Go's netpoller,
	// which prevents forceCloseOutput's reader.Close() from waking a blocked
	// io.Copy reader if a setsid() descendant keeps the pipe write end open.
	rawConn, err := reader.SyscallConn()
	if err != nil {
		return false, true, err
	}
	var (
		revents int16
		pollErr error
	)
	ctrlErr := rawConn.Control(func(fd uintptr) {
		deadline := time.Now().Add(delay)
		timeout := streamPipePollTimeout(delay)
		pollFD := []unix.PollFd{{
			Fd:     int32(fd),
			Events: unix.POLLHUP,
		}}
		for {
			if _, err := poll(pollFD, timeout); err != nil {
				if errors.Is(err, unix.EINTR) {
					timeout = streamPipePollTimeout(time.Until(deadline))
					continue
				}
				pollErr = err
				return
			}
			break
		}
		revents = pollFD[0].Revents
	})
	if ctrlErr != nil {
		return false, true, ctrlErr
	}
	if pollErr != nil {
		return false, true, pollErr
	}
	if revents&unix.POLLNVAL != 0 {
		return false, true, errors.New("poll streamed command output: invalid pipe")
	}
	return revents&unix.POLLHUP != 0, true, nil
}

func streamPipePollTimeout(delay time.Duration) int {
	if delay <= 0 {
		return 0
	}
	timeout := int(delay / time.Millisecond)
	if delay%time.Millisecond != 0 {
		timeout++
	}
	return timeout
}
