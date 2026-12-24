// Package jitter draws the random samples used to spread retries, polls and
// reconnects across clients. Samples come from crypto/rand so no caller has to
// reason about seeding.
package jitter

import (
	"crypto/rand"
	"encoding/binary"
	"time"
)

// Float64 returns a uniform sample in [0, 1).
//
// If the system source fails it returns the midpoint: every caller scales a
// delay by the sample, and a zero would turn a backoff into a hot loop.
func Float64() float64 {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0.5
	}
	// 53 bits is the full precision of a float64 mantissa.
	return float64(binary.LittleEndian.Uint64(raw[:])>>11) / (1 << 53)
}

// UpTo returns a uniform duration in [0, max), or 0 when max is not positive.
func UpTo(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(Float64() * float64(max))
}
