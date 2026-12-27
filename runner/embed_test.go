package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

// The embedded bytes are runner.py as checked out, and the digest is theirs.
func TestSourceIsRunnerPy(t *testing.T) {
	onDisk, err := os.ReadFile("runner.py")
	if err != nil {
		t.Fatalf("read runner.py: %v", err)
	}
	if !bytes.Equal(Source, onDisk) {
		t.Fatalf("embedded Source (%d bytes) differs from runner.py (%d bytes)", len(Source), len(onDisk))
	}
	sum := sha256.Sum256(onDisk)
	if want := hex.EncodeToString(sum[:]); SourceSHA256 != want {
		t.Fatalf("SourceSHA256 = %s, want %s", SourceSHA256, want)
	}
}
