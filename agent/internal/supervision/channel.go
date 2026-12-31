package supervision

// ChannelClosed reports whether ch is closed, without blocking. A nil channel
// is never closed.
func ChannelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
