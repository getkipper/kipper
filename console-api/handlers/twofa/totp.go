// Package twofa manages authenticator app enrollment. The console API checks
// codes before destructive operations such as cluster migrations. When
// two-factor sign-in is enabled, Dex checks the same factor after the
// password.
package twofa

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // HMAC-SHA1 matches the algorithm in the enrollment URI
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"time"
)

const (
	// totpStep is the RFC 6238 time step.
	totpStep   = 30 * time.Second
	totpDigits = 6
	// totpSkew accepts one step either side of now, absorbing clock drift
	// between the server and the phone.
	totpSkew = 1
)

// totpCode computes the RFC 6238 code for one counter value.
func totpCode(secret []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	code := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, code%1_000_000)
}

// matchCode returns the first matching time step within the clock skew window.
// It skips used counters to prevent replay and checks all remaining candidates
// with subtle.ConstantTimeCompare.
func matchCode(secret []byte, code string, now time.Time, lastCounter uint64) (uint64, bool) {
	current := uint64(now.Unix()) / uint64(totpStep.Seconds()) //nolint:gosec // G115: Unix time is positive for all relevant dates
	matched := uint64(0)
	found := false
	for delta := -totpSkew; delta <= totpSkew; delta++ {
		candidate := current
		if delta < 0 {
			candidate -= uint64(-delta)
		} else {
			candidate += uint64(delta)
		}
		if candidate <= lastCounter {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, candidate)), []byte(code)) == 1 && !found {
			matched = candidate
			found = true
		}
	}
	return matched, found
}
