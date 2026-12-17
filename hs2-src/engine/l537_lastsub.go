package engine

import (
	"log"
	"sync/atomic"
	"time"
)

// l537 HS2_L537_LASTSUB (default off; Iran side; no wire change).
//
// lab2 l534/l537 (prod-like load, heavy 4 x 20 Mbit/s, HS2_MCONN_TRACE_PORT
// 2091): a heavy download sat at 0 for the rest of the run with no error
// (l534 p3B 80 s, l537 t2b 175 s, even before the IP cut). Trace of t2b:
//   - Iran: sub 0 died (EOF) at 16.5 s; the hole it left was refilled only at
//     31.3 s; meanwhile the reorder buffer was full (ooo 56 MB), so Iran's
//     readers stopped and the exit's sub 3 stood at a full smux window;
//   - the exit's b449 took that back-pressure for a stuck primary (sub 2
//     "ended", sub 3 "no target");
//   - Iran's lite tick saw sub 3 "idle both ways" for 10 s (nothing read on
//     it: Iran itself was not reading) and closed it bare at 29.6 s — the
//     exit's only sub: the exit ended the conn at 32.6 s ("every sub died",
//     3.9 MB more sent than Iran ever got);
//   - Iran: sub 2 died at 31.3 s, sub 3 (retired by Iran) went at 57.8 s —
//     a retired sub's end is "clean" on Iran (closedCleanLocked), so the
//     conn kept 0 subs, never ended, never opened another: the user read
//     the 71 MB it held and then waited forever.
//
// With the key:
//   - (idle, HS2_L537_IDLEHOLD, default off, its own key) the lite tick does not close an idle second sub while the
//     conn's receive side holds a hole (out-of-order bytes waiting, no
//     delivery for gapRoomAfter) or a full ready buffer (b459's heavy
//     hedge drop is left as it is): a sub is then idle because our readers
//     stopped, and it
//     may carry the peer's only copy (or the resend of the hole);
//   - (last) a retired sub that leaves the conn with no sub at all, while
//     the peer has not finished, the user has not closed and no open is in
//     flight, is not a clean end: the every-sub-died branch runs (rr156
//     rescue join, else the end), so the user gets an error (and its app a
//     reconnect) instead of a silent stall.
var l537LastSub, l537IdleHold atomic.Bool

func init() {
	l537LastSub.Store(envBoolDefault("HS2_L537_LASTSUB", true))
	l537IdleHold.Store(envBoolDefault("HS2_L537_IDLEHOLD", true))
}

var l537Stat struct {
	idleHeld atomic.Uint64 // idle second-sub closes skipped (receive hole / full ready)
	lastSub  atomic.Uint64 // last-sub retires taken as an unclean end
}

// l537RecvBusyLocked (m.mu held; takes m.r.mu, the mgr's order): the
// conn's receive side holds a hole with no delivery for gapRoomAfter (a
// stripe's ordinary reorder is younger), or a full ready buffer (t2b: the
// user's 35-71 MB held stopped the readers; gapCheck then keeps
// lastProgress fresh, so the hole rule alone does not see it). l537 q1/q2:
// with this hold the runs ended with ~15-20 more links up (not yet
// explained) — hence its own key.
func (m *mConn) l537RecvBusyLocked(now time.Time) bool {
	r := &m.r
	r.mu.Lock()
	busy := len(r.ooo) > 0 && now.Sub(r.lastProgress) > gapRoomAfter || r.readyBytes >= mRecvBuf
	r.mu.Unlock()
	return busy
}

// l537IdleHoldLocked (m.mu held; the Iran lite tick, before an idle second
// sub is closed; not for b459's heavy hedge drop): true keeps s.
func (m *mConn) l537IdleHoldLocked(s *msub, now time.Time) bool {
	if !l537IdleHold.Load() || !m.iran || !m.l537RecvBusyLocked(now) {
		return false
	}
	if n := l537Stat.idleHeld.Add(1); n <= 20 || n%200 == 0 {
		log.Printf("mconn l537 lastsub: idle second sub %d kept (receive hole or full buffer; %d so far)", s.idx, n)
	}
	m.tr.ev("l537: idle second sub %d kept (receive hole or full buffer)", s.idx)
	return true
}

// l537LastRetireLocked (m.mu held; subGone after s was removed): true when
// a clean (retired) end of s must be taken as every sub dead.
func (m *mConn) l537LastRetireLocked(s *msub) bool {
	if !l537LastSub.Load() || !m.iran || !s.retired || len(m.subs) > 0 ||
		m.ended || m.closing || m.peerFin || m.handshaking {
		return false
	}
	if m.lightOpening || m.stOpening || m.bulkOpening {
		m.l540NotePendLocked(s) // l540 LASTOPEN: decided once that open is over (l540_lastopen.go)
		return false
	}
	if n := l537Stat.lastSub.Add(1); n <= 20 || n%200 == 0 {
		log.Printf("mconn l537 lastsub: last sub %d retired with the conn open: every-sub-died path (%d so far)", s.idx, n)
	}
	m.tr.ev("l537: last sub %d retired, conn open: every-sub-died path", s.idx)
	return true
}
