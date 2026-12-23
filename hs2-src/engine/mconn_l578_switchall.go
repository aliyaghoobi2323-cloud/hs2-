package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l578 HS2_L578_SWITCHALL (default on since rc15p18; both sides, no wire change).
//
// Lab1 l578 C3 (946ef65c on both ends, seven of eight Iran IPs cut, 40 calls):
// four calls froze for 19 to 20 s, until the dark links died. All four are the
// exit's darkcall switch to the fresh sub, logged covered=true: the range it
// resends ends at the first sequenced chunk of the dark primary's queue and
// starts as many bytes before it as the link has not taken. Both hold only
// while that sub carried its chunks in offset order. The resends of b270 and
// cs223 put older chunks on it (its queue's front), so the range starts late
// or ends early and a chunk between is on neither sub. Iran then waits behind
// that hole (next=237920 with 700 chunks above it).
//
// With the key a covered switch of a kept call also puts on the new primary
// every kept chunk of the old one that it neither holds nor was just given
// (b270ResendLocked). The receiver drops by offset what it has.
var l578SwitchAll atomic.Bool

func init() { l578SwitchAll.Store(envBoolDefault("HS2_L578_SWITCHALL", true)) }

var l578SwStat struct{ sw, chunks atomic.Uint64 }

func l578SwLogPart() string {
	return fmt.Sprintf(" | l578 switchall %v switches %d chunks %d", l578SwitchAll.Load(), l578SwStat.sw.Load(), l578SwStat.chunks.Load())
}

func (m *mConn) l578SwitchAllLocked(p, to *msub, now time.Time) {
	if !l578SwitchAll.Load() || p == to || p.bulk.Load() || to.bulk.Load() || m.mode != planeLight {
		return
	}
	if n := m.b270ResendLocked(p, to, false, now); n > 0 {
		l578SwStat.sw.Add(1)
		l578SwStat.chunks.Add(uint64(n))
		m.tr.ev("l578: covered switch, %d kept chunks of sub %d on sub %d too", n, p.idx, to.idx)
	}
}
