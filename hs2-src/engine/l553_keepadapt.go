package engine

import (
	"fmt"
	"sync/atomic"
)

// ---- l553 HS2_L553_KEEPADAPT (default on since rc15p12; sender side; needs HEAVYKEEP) --
//
// l543 caps a heavy lite conn's keep ring at HS2_L543_KEEP_MB (6 MB). When
// the in-flight bytes (written-not-consumed plus live subs' queues) exceed
// that cap, a cut of the primary's path still leaves a range with no copy
// ("ring cap" kind: darkcall covered=false although HEAVYKEEP is on).
//
// With the key on, the per-conn cap follows the in-flight need up to
// HS2_L553_KEEP_MAX_MB (default 16), but only while the global keep budget
// l543Max is less than half spent; past half, every ring is back to the
// fixed 6 MB cap, so with many heavy users the budget is shared as before
// and the total stays bounded by the same l543Max (RAM/10). The wire is
// unchanged. Counter on the rescue-rec line: "l553 adapt on B big N" (keep
// targets that went above the 6 MB cap).

var (
	l553Adapt atomic.Bool
	l553MaxB  = 16 << 20
	l553Stat  struct {
		big atomic.Uint64
	}
)

func init() {
	l553Adapt.Store(envBoolDefault("HS2_L553_KEEPADAPT", true))
	l553MaxB = max(envIntDefault("HS2_L553_KEEP_MAX_MB", 16), 1) << 20
}

// l543CapB: the per-conn keep cap now.
func l543CapB() int {
	if !l553Adapt.Load() || l553MaxB <= l543KeepB {
		return l543KeepB
	}
	if l543Stat.mem.Load() >= l543Max.Load()/2 {
		return l543KeepB
	}
	return l553MaxB
}

func l553LogPart() string {
	return fmt.Sprintf(" · l553 adapt %v big %d", l553Adapt.Load(), l553Stat.big.Load())
}
