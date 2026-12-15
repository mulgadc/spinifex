package ebsdump

import (
	"strconv"
	"strings"
)

// Key prefixes, under a volume prefix, of the objects whose names carry an
// epoch.
var mapPrefixes = []string{"map/head.", "map/delta.", "map/base."}

const chunkPrefix = "chunks/chunk."

// KeyEpoch returns the epoch in an object key of the form
// <prefix>/map/{head,delta,base}.<e>.<n> or <prefix>/chunks/chunk.<e>.<id>.bin.
// A legacy chunk key, chunk.<id>.bin, has epoch 0. Other keys give false.
func KeyEpoch(key string) (uint64, bool) {
	_, rel, ok := strings.Cut(key, "/")
	if !ok {
		return 0, false
	}
	for _, p := range mapPrefixes {
		if rest, ok := strings.CutPrefix(rel, p); ok {
			e, n, ok := strings.Cut(rest, ".")
			if !ok || !isDigits(n) {
				return 0, false
			}
			return parseEpoch(e)
		}
	}
	rest, ok := strings.CutPrefix(rel, chunkPrefix)
	if !ok {
		return 0, false
	}
	rest, ok = strings.CutSuffix(rest, ".bin")
	if !ok {
		return 0, false
	}
	e, id, qualified := strings.Cut(rest, ".")
	if !qualified {
		if !isDigits(e) {
			return 0, false
		}
		return 0, true
	}
	if !isDigits(id) {
		return 0, false
	}
	return parseEpoch(e)
}

func parseEpoch(s string) (uint64, bool) {
	if !isDigits(s) {
		return 0, false
	}
	e, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return e, true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// MaxEpoch is the highest epoch in the keys of objects.
func MaxEpoch(objects []Object) uint64 {
	var highest uint64
	for _, o := range objects {
		if e, ok := KeyEpoch(o.Key); ok && e > highest {
			highest = e
		}
	}
	return highest
}
