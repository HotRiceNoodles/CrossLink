// Package loopthrottle is the seam between the commercial loop scanner, which
// throttles keys it caught looping, and the key-level RPM limiter that
// enforces it. It is a leaf package on purpose: the scanner lives in service,
// which middleware already imports, so the key and the on/off flag can only
// be shared from here.
package loopthrottle

import (
	"strconv"
	"sync/atomic"
)

// enabled mirrors the scanner's throttle_enabled setting. The limiter reads
// it to decide whether a key without an RPM limit of its own is worth a Redis
// call at all: off (the default, and the only state in a community build)
// costs nothing, on means every key is checked.
var enabled atomic.Bool

// Key is the Redis key the scanner throttles keyID with: it holds the
// throttled RPM and expires when the throttle ends.
func Key(keyID int64) string {
	return "loopthrottle:key:" + strconv.FormatInt(keyID, 10)
}

// RPMKey is the per-minute counter of a throttled key that has no RPM limit
// of its own. A key with one is counted on its usual ratelimit:key:<id> counter
// inside the same call; without one, that name belongs to the global limiter
// and counting on it too would double every request.
func RPMKey(keyID int64) string {
	return "loopthrottle:rpm:" + strconv.FormatInt(keyID, 10)
}

// Enabled reports whether the scanner currently throttles looping keys.
func Enabled() bool { return enabled.Load() }

// SetEnabled is called by the scanner whenever it reads its configuration.
func SetEnabled(v bool) { enabled.Store(v) }
