package pgmem

import (
	"bytes"
	"testing"
)

// A saved snapshot names the build it came from: changing any embedded artifact
// of the backend, or pgmem's module version, changes engineID, so LoadSnapshot
// refuses a stream an older or newer pgmem saved.
func TestEngineIDCoversEveryArtifact(t *testing.T) {
	artifacts, version := engineArtifacts(), moduleVersion()
	if got := engineDigest(artifacts, version); got != engineID() {
		t.Fatalf("engineID = %s, want the digest of the artifacts, %s", engineID(), got)
	}

	for i, artifact := range artifacts {
		if len(artifact) == 0 {
			t.Fatalf("artifact %d is empty", i)
		}

		changed := make([][]byte, len(artifacts))
		copy(changed, artifacts)
		changed[i] = bytes.Clone(artifact)
		changed[i][len(artifact)/2] ^= 0xff

		if engineDigest(changed, version) == engineID() {
			t.Errorf("changing artifact %d leaves engineID as it was", i)
		}
	}

	if engineDigest(artifacts, version+"+changed") == engineID() {
		t.Error("changing the module version leaves engineID as it was")
	}
}
