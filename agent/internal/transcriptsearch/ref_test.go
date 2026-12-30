package transcriptsearch

import "testing"

func TestTranscriptRef_RejectsMalformed(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "01JABC", "local:", "local:../etc", "proj:onlyonepart", "weird:01J"} {
		if _, _, err := DecodeRef(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
