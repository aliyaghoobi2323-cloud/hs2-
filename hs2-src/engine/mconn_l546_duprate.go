package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l546 HS2_L546_DUPRATE (default on since rc15p13, `=0` off; sender side; no wire change): a dup
// window that ends long (w >= 2*mHeavyWindow) counts as "quiet" and turns
// duplication back on. The window is closed only at the next Write
// (noteWriteLocked), so a heavy writer whose Write stalled on backpressure
// (lab2 l543 r3B: "dup false -> true (window 3.7 s, 9 MB)") looked quiet: dup
// re-opened every ~3 s for the first 32-64 KB, those chunks found the
// primary's queue full and went ONLY on the second sub; when that sub's path
// was cut, the hole sat behind 13.5 MB of later bytes, beyond the HEAVYKEEP
// ring (6 MB): "a sub died holding the only copy", reset.
//
// With the key on, a long window is quiet only if the writer really was
// idle: the previous Write returned at least mHeavyWindow before this one
// began. A writer that was busy (it returned < mHeavyWindow ago) and sent
// more than mDupMaxRate in that window keeps dup off. Bursty light conns
// (burst, think time, burst) still re-open dup exactly as before.
var l546DupRate atomic.Bool

func init() { l546DupRate.Store(envBoolDefault("HS2_L546_DUPRATE", true)) }

var l546Stat struct {
	held atomic.Uint64 // long dup windows of a busy writer that kept dup off
}

func l546LogPart() string {
	return fmt.Sprintf(" · l546 duprate on %v held %d", l546DupRate.Load(), l546Stat.held.Load())
}

// l546HoldLocked (noteWriteLocked, under m.mu, at a window's end of length
// w): whether the window that would re-open duplication is a busy writer's
// stall, not a quiet conn.
func (m *mConn) l546HoldLocked(now time.Time, w time.Duration) bool {
	if !l546DupRate.Load() || w < 2*mHeavyWindow || m.dupBytes <= mDupMaxRate {
		return false
	}
	if m.l546WEnd.IsZero() || now.Sub(m.l546WEnd) >= mHeavyWindow {
		return false // idle between Writes: quiet, dup again
	}
	l546Stat.held.Add(1)
	m.tr.ev("l546: dup window of a busy writer ended long (%v, %d bytes): dup stays off", w.Round(time.Millisecond), m.dupBytes)
	return true
}
