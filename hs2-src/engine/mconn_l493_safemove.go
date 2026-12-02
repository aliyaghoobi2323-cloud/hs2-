package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l493 HS2_L493_SAFEMOVE (default on since rc15p5, =0 off): a b449 move must not strand bytes
// whose only copy is on the stuck primary.
//
// Lab l493t (lab1, THR 16 kb/s on a quarter of the links per 15 s cycle,
// trace 2090/2091): of the "a sub died holding the only copy" resets that
// followed a b449/SLOWPRI move on the same conn within 3 s (Z 28, DUPHOLD
// 101, S 78), all but 6 were the b449 hard move (keep=false): a burst/heavy
// download past the sub resend scope (no kept chunks) whose primary sat
// 8 s (b449HardFor) without a dequeue on a policed link; the exit ended the
// primary, its queue (49141 B) had no other copy and subGone reset the conn
// at once. A policed or browned-out link only crawls (the lab's policing
// moves on every 15 s), so the reset cut downloads that would have resumed.
//
// Now, with the key, a move whose chunks are not kept (keep=false, the hard
// path and the keep path's fall back to any sub) is not made while the
// stuck time is under HS2_L493_SAFEMOVE_MS (default 30000): the conn keeps
// its primary (it resumes when the link does; a kept-chunk move is still
// made as soon as a resend target exists). Past the cap the old move (and
// its reset) runs, so a dead link still ends the conn instead of a hang.
// Moves with kept chunks (keep=true) are untouched: subGone resends them.
var (
	l493SafeMove   = envBoolDefault("HS2_L493_SAFEMOVE", true) // rc15p5 default on (=0 off)
	l493SafeMoveMx = time.Duration(envIntDef("HS2_L493_SAFEMOVE_MS", 30000)) * time.Millisecond
	l493SafeStat   struct {
		held   atomic.Uint64 // conns whose unsafe move was held (first hold per stuck episode)
		capped atomic.Uint64 // ... moved anyway past the cap
	}
)

// l493SafeHoldLocked (under m.mu): true when the unsafe (keep=false) move of
// the stuck primary p is held this tick.
func (m *mConn) l493SafeHoldLocked(p *msub, stuck time.Duration, keep bool) bool {
	if !l493SafeMove || keep {
		return false
	}
	if stuck >= l493SafeMoveMx {
		if m.l493SafeP == p {
			l493SafeStat.capped.Add(1)
			m.l493SafeP = nil
		}
		return false
	}
	if m.l493SafeP != p {
		m.l493SafeP = p
		l493SafeStat.held.Add(1)
		m.tr.ev("l493s: primary sub %d stuck %v with %d queued, no kept copy: move held (cap %v)", p.idx, stuck.Round(time.Millisecond), p.queueLocked(), l493SafeMoveMx)
	}
	return true
}

func l493SafeLogPart() string {
	if !l493SafeMove {
		return ""
	}
	return fmt.Sprintf(" · safemove held %d capped %d", l493SafeStat.held.Load(), l493SafeStat.capped.Load())
}
