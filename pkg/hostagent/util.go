package hostagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
	"unicode/utf8"
)

// firstNonEmpty is the first of a, b that is not empty.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sleepCtx waits d or until ctx ends, and reports whether the wait ended by time.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// tailText is the last at most n bytes of s, cut on a rune boundary, and whether it cut anything.
func tailText(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:], true
}

// headText is the first at most n bytes of s, cut on a rune boundary: a command's first characters
// for the log line.
func headText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	end := n
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// sha256Hex is the hex SHA-256 of s.
func sha256Hex(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	out := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(out, sum[:])
	return out
}
