package util

import (
	"crypto/rand"
	"encoding/hex"
)

// InternalTokenHeader authorizes ankerctl's own ffmpeg readers on /video.
const InternalTokenHeader = "X-Ankerctl-Internal"

var internalToken = func() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return hex.EncodeToString(b)
}()

// InternalToken is random per process. It keeps the API key out of ffmpeg
// argument lists, which every local user can read.
func InternalToken() string { return internalToken }
