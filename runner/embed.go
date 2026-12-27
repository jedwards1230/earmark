// Package runner embeds the ASR runner's source (runner.py) in the earmark
// binary, so the server can hand the runner's self-update the exact file of
// its own build (GET /api/v1/asr/runner-source, CONTRACT §2.12.3) and the
// runner host needs no route to GitHub.
//
// runner.py itself is Python and runs on the GPU host; this file is the only
// Go in the directory. go:embed cannot reach a parent directory, which is why
// the package lives here rather than next to its consumer (internal/mcp).
package runner

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

// Source is runner/runner.py as of this build, byte for byte.
//
//go:embed runner.py
var Source []byte

// SourceSHA256 is the lowercase hex SHA-256 of Source, sent with it in the
// X-Runner-Source-SHA256 header for the runner to verify.
var SourceSHA256 = func() string {
	sum := sha256.Sum256(Source)
	return hex.EncodeToString(sum[:])
}()
