package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l599 HS2_L599_JOINWATCH (default on; needs HS2_L596_IDLEDARK; both sides, no wire change).
//
// Seven of eight Iran IPs cut, 150 light echo conns: 20 to 37 of them got no
// answer for 10 s, with HS2_L595_UPKEEP off and on alike. The trace of 116
// such failures (lab1 l599, C1 and C2): in 106 the exit had the message, its
// reply was written, and Iran had opened a live sub 0.7 to 1.4 s after the
// cut; the reply stayed on the exit's old subs, both dark. Nobody looked
// again: the reply rode two subs, so it was no lone copy for l596; the exit's
// links were not yet silent for l477's or l480's bar when the fresh sub
// joined; and a hedged conn is not in rrConns, so the darkcall timer never
// visits it. A reply written after the join went to the old, dark primary.
//
// With the key a sub that joins a light conn beside a link that has read
// nothing for l599Quiet puts the conn on l596's watch list, with every kept
// byte in scope. The list's own rules do the rest: a link silent for
// max(300 ms, 3 x srtt) with a write pending gives its bytes to a live sub,
// each once, at most l477TailMax a tick, and l477 moves the primary.
var l599On atomic.Bool

func init() { l599On.Store(envBoolDefault("HS2_L599_JOINWATCH", true)) }

// l599Quiet: a busy link reads every few ms, so a healthy join is not watched.
const l599Quiet = 200 * time.Millisecond

var l599Joins atomic.Uint64 // joins that put a conn on the list, or widened its watch

func l599LogPart() string {
	return fmt.Sprintf(" · l599 joinwatch %v joins %d", l599On.Load(), l599Joins.Load())
}

// l599JoinLocked (addSubLocked): nw joined m.
func (m *mConn) l599JoinLocked(nw *msub, nowc int64) {
	if !l599On.Load() || !m.lite || m.mode != planeLight || m.stN > 0 || m.ended || m.closing {
		return
	}
	for _, s := range m.subs {
		if s == nw || s.dead || s.retired || s.bulk.Load() || !l599QuietLink(s, nowc) && !p32JoinWatchLocked(s) {
			continue
		}
		if m.l596LoneLocked(0); m.l596Reg {
			m.l596Off = 0
			l599Joins.Add(1)
		}
		return
	}
}

func l599QuietLink(s *msub, nowc int64) bool {
	if h := l596SilentHook.Load(); h != nil {
		return (*h)(s)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false
	}
	rd := mtr.lastRd.Load()
	return rd != 0 && time.Duration(nowc-rd) >= l599Quiet
}
