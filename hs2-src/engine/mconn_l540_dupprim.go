package engine

import (
	"fmt"
	"sync/atomic"
)

// l540 HS2_L540_DUPPRIM (default off, both sides; no wire change): a lite
// connection that keeps no copies never puts the ONLY copy of a chunk on a
// non-primary sub while its primary is live: the write waits for room on
// the primary (as the one-copy path does), the other subs still take their
// copies.
//
// lab2 l538 r4B (heavy lite download 2091, both sides traced; l537 q2B, l538
// r2B x3 and r3A the same signature): a lite heavy conn is over the sub-resend
// scope and is not a call, so it keeps nothing (anyKeepLocked false). Its dup
// window re-opens every ~3 s for 64 KB (noteWriteLocked); the first chunk of
// that window found the primary's queue full and went ONLY on sub 1 (Iran's
// trace every ~3 s: "gap opens at X: sub 0 brought [X+16395,...)", then "sub
// 1 [X,...) at next X"). 2 s into the 30 s cut of Iran .3, Kharej's dup
// chunk [267274229,267290624) went only on sub 1, whose link was on .3: its
// TCP retransmitted into the cut (unacked 42 -> 170 segments), Iran retired
// sub 1 as idle (CLOSE-REQ never arrived), no kept copy existed for any
// resend rule, and RTO backoff put the next retransmission past the uncut +
// 30 s gap timeout: "missing bytes never arrived", the heavy user's download
// reset at +122 s although sub 0 had carried every other byte.
//
// With the key on, sendLocked's duplicating path waits (b449 armed, like the
// one-copy path) when the primary is live (not dead, retired, closing, dark
// or l480-skipped) but full and the connection keeps no copies (no stripe,
// call or sub-resend keep): the chunk then rides the primary (and every
// other sub with room), so a non-primary sub never holds bytes nobody can
// resend. A dark or skipped primary keeps the old rule (the copy on another
// sub is the only way forward). Kept conns (calls, small conns) are
// unchanged: their resend rules cover a lost second sub.
var l540DupPrim atomic.Bool

func init() { l540DupPrim.Store(envBoolDefault("HS2_L540_DUPPRIM", false)) }

var l540Stat struct {
	waits atomic.Uint64 // dup sends that waited for the primary instead of a lone copy elsewhere
}

func l540LogPart() string {
	return fmt.Sprintf(" · l540 dupprim on %v waits %d", l540DupPrim.Load(), l540Stat.waits.Load())
}

// l540DupPrimWaitLocked (sendLocked's duplicating path, under m.mu): the
// chunk must wait for the primary p instead of going only on other subs.
func (m *mConn) l540DupPrimWaitLocked(p, sk *msub, n int) bool {
	if !l540DupPrim.Load() || !m.lite || m.stN != 0 || p == nil || p == sk {
		return false
	}
	if p.dead || p.retired || p.closeHS || p.closeAfter || b262DarkLocked(p) || p.fits(n) {
		return false
	}
	return !m.anyKeepLocked()
}
