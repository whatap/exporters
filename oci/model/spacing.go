package model

import (
	"math"
	"time"
)

// RequestSpacing converts a request rate to a minimum delay. Check the
// floating-point value before conversion: a duration cannot hold 2^63 ns.
func RequestSpacing(rps float64) (time.Duration, bool) {
	nanos := math.Ceil(float64(time.Second) / rps)
	if !(nanos > 0 && nanos < 1<<63) {
		return 0, false
	}
	return time.Duration(nanos), true
}
