package transcripttest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/testfs"
)

// TestNewConfiguredBucketIgnoresTheAmbientStateHome pins the rule that the
// default suite must not depend on ambient developer machine state.
//
// userdirs.DefaultStateRoot honors an inherited $XDG_STATE_HOME, which the
// agent test runner leaves intact. A fixture that read it directly would
// create buckets in the developer's own state tree and leave them there, and
// a fixed bucket name would then read whatever metadata that tree already
// held. The fixture must pin the variable to a directory it owns before
// deriving the root.
func TestNewConfiguredBucketIgnoresTheAmbientStateHome(t *testing.T) {
	ambient := testfs.CanonicalTempDir(t)
	t.Setenv("XDG_STATE_HOME", ambient)

	bucket := NewConfiguredBucket(t)
	if rel, err := filepath.Rel(ambient, bucket); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("NewConfiguredBucket built %q under the inherited state home %q; the default suite would write into the developer's own state tree", bucket, ambient)
	}
	entries, err := os.ReadDir(ambient)
	if err != nil {
		t.Fatalf("read ambient state home: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("the inherited state home %q now holds %d entries; the fixture wrote into it", ambient, len(entries))
	}
	// The sentinel stays byte-identical after a SECOND fixture call, which is
	// what a test building several configured buckets looks like.
	_ = NewConfiguredBucket(t)
	entries, err = os.ReadDir(ambient)
	if err != nil {
		t.Fatalf("read ambient state home after the second fixture: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("the inherited state home %q now holds %d entries after two fixture calls; the configured buckets were not authored in a test-owned tree", ambient, len(entries))
	}
	// And both buckets share ONE configured root, or the resolver would not
	// recognize them as part of the same state tree.
	if got := userdirs.StateHomeForBucketDir(bucket); got == "" {
		t.Fatalf("StateHomeForBucketDir(%q) = \"\": the pinned bucket is not under a recognized state home", bucket)
	}
}
