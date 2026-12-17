package identifiers

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"strings"
)

// GenerateResourceID generates a unique resource ID with the given prefix.
// Format: {prefix}-{17 hex chars} using crypto/rand.
func GenerateResourceID(prefix string) string {
	b := make([]byte, 9)
	if _, err := rand.Read(b); err != nil {
		//nolint:forbidigo // Continuing after the CSPRNG fails could create predictable resource IDs.
		panic("crypto/rand failed: " + err.Error())
	}
	return prefix + "-" + hex.EncodeToString(b)[:17]
}

// GenerateResourceID64 is GenerateResourceID with the first hex digit 0, so
// the 17 digits are one 64-bit number, as a GENEVE endpoint ID carries it.
func GenerateResourceID64(prefix string) string {
	id := GenerateResourceID(prefix)
	n := len(prefix) + 1
	return id[:n] + "0" + id[n+1:]
}

// ResourceID64 returns the 64-bit number of an ID from GenerateResourceID64.
func ResourceID64(id, prefix string) (uint64, bool) {
	digits, ok := strings.CutPrefix(id, prefix+"-")
	if !ok || len(digits) != 17 || digits[0] != '0' {
		return 0, false
	}
	n, err := strconv.ParseUint(digits[1:], 16, 64)
	return n, err == nil
}
