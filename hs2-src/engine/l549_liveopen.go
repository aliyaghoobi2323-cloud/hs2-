package engine

import (
	"log"
	"sync/atomic"
)

// l549 HS2_L549_LIVEOPEN (default off; Iran side, lite; no wire change).
//
// lab2 l546 (archive res-l546.tgz, heavy 4 x 20 Mbit/s, trace on 2091): the
// four "every sub died" heavy resets (r3B x2, r7B, r9B) share one chain, and
// the same chain shows in arm A (r8A), so it is not made by HEAVYKEEP or
// DUPRATE (r3B never engaged HEAVYKEEP: want 0):
//  1. the exit's subs stop writing (queue 4-15 MB, kernel unacked=0
//     notsent=0) and b449 ends them one by one ("lite primary stuck"), the
//     last with "no target";
//  2. that last exit sub got no byte to Iran, so Iran's lite tick takes it
//     for an idle second sub and closes it (CLOSE-REQ or bare retire);
//  3. Iran's own primary then dies (the exit had ended it, EOF seen seconds
//     later): every sub left is retired/closing, but the reopen rule
//     counts len(m.subs) < 2, so no sub is opened while retiring subs
//     remain. The exit has no target for its kept bytes; once the last
//     retiring sub goes, l537 LASTSUB ends the conn (r3B: the stale hole was
//     even refilled 4 s before the end, 48 s late).
//
// With the key, Iran opens a light sub when the conn is open and no sub is
// live (every one dead, retired or closing): the exit's b449 / sub resend
// then has a target. Only that state counts, so the usual idle second-sub
// close (one live sub left) opens nothing new: no churn.
var l549LiveOpen atomic.Bool

func init() { l549LiveOpen.Store(envBoolDefault("HS2_L549_LIVEOPEN", true)) }

var l549Stat struct {
	opens atomic.Uint64 // light opens because no live sub was left
}

// l549NoLiveLocked (m.mu held): every sub of the conn is dead, retired or
// closing, and at least one such sub still holds len(m.subs) up.
func (m *mConn) l549NoLiveLocked() bool {
	if len(m.subs) == 0 {
		return false // the plain rule (len < 2) opens already
	}
	for _, s := range m.subs {
		if !s.dead && !s.retired && !s.closeHS && !s.closeAfter && !s.b449Kill {
			return false
		}
	}
	return true
}

// l549NoLiveOpenLocked (m.mu held; Iran lite tick): open a light sub
// because no live sub is left. Not held back by b459's heavy no-reopen
// rule (hedge3NoReopenLocked): that rule stops a second sub that would only
// carry holes; here there is no first one. Key off: false.
func (m *mConn) l549NoLiveOpenLocked() bool {
	return l549LiveOpen.Load() && m.iran && !m.ended && !m.closing && !m.handshaking && m.l549NoLiveLocked()
}

// l549NoteOpenLocked (m.mu held): count and trace an open made only by this rule.
func (m *mConn) l549NoteOpenLocked() {
	if !m.l549NoLiveOpenLocked() {
		return
	}
	if n := l549Stat.opens.Add(1); n <= 20 || n%200 == 0 {
		log.Printf("mconn l549 liveopen: no live sub (%d retiring): light sub opened (%d so far)", len(m.subs), n)
	}
	m.tr.ev("l549: no live sub (%d retiring): opening a light sub", len(m.subs))
}
