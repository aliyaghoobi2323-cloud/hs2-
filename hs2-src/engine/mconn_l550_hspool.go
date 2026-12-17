package engine

import (
	"log"
	"sync/atomic"
	"time"
)

// l550 HS2_L550_HSPOOL (default off, Iran; no wire change): the close
// handshake for a sub opened on a link whose own kindInfo was not answered yet.
//
// A sub learns at its open whether its exit reads CLOSE-REQ (peerCloseHS:
// the flag in the link's own peerInfo). With HS2_FAST_LINK a new link carries
// users at once when the pool already holds the exit's answer (exitInfo,
// fastlink.go), so a sub opened there in the first round trip(s) of the link
// had peerInfo nil and closeHS=false for its whole life: the idle rule then
// closed it on its own ("lite: close idle second sub", no CLOSE-REQ). lab3
// l547: ~10% of the idle closes on the heavy port were these, and in p1B one
// of them was Kharej's last live sub with 9.8 MB queued (every sub died).
// Of the no-handshake closes in p1B, most were on links that did the
// handshake later in the run (their info came after the sub opened).
//
// With the key on:
//   - at the open, a link with no peerInfo yet takes the pool's answer
//     (exitInfo: the same exit process, cleared when the last link goes);
//   - mconnCloseHS() looks again at the link's own peerInfo, so a sub whose
//     link learned the flag after its open closes through the handshake.
//
// A link whose peerInfo says the exit has no flag stays without it (an older
// exit never gets CLOSE-REQ).
var l550HSPool atomic.Bool

func init() { l550HSPool.Store(envBoolDefault("HS2_L550_HSPOOL", true)) }

// l550CloseHSAtOpen: closeHS for a sub opened on l.
func l550CloseHSAtOpen(lm *LinkManager, l Link) bool {
	if peerCloseHS(l) {
		return true
	}
	if !l550HSPool.Load() || lm == nil {
		return false
	}
	if mtr := linkMeterOf(l); mtr == nil || mtr.peerInfo.Load() != nil {
		return false // the link's own answer rules
	}
	pi := lm.exitInfo.Load()
	return pi != nil && pi.V2 && pi.Flags&flagMConnCloseHS != 0
}

// l550LateHS: s's link learned the flag after s opened.
func (s *mconnSub) l550LateHS() bool {
	if s.closeHS || s.hsLink == nil || !l550HSPool.Load() {
		return s.closeHS
	}
	return peerCloseHS(s.hsLink)
}

// l550 HS2_L550_IDLELAST (default off, Iran; no wire change): no idle close
// of a second sub that Kharej sent on after its last record on our primary.
//
// lab3 l550 d1B (heavy 1 stalled to the end, l547 code, no LASTSUB): Kharej's
// b449 ended its primaries one after another under back-pressure (Iran's
// reader slow) and moved to sub 38; on Iran sub 34 stayed primary, half dead
// (Kharej had ended it, nothing read on it since). With Kharej's queue stuck
// (2 MB, smux window full) sub 38 was idle both ways for mLiteIdle, so Iran
// closed it — through the handshake, the sub being Kharej's last one — and
// then sub 34 died: Iran was left with retired subs only, 0 subs at the
// CLOSE-DONE, no end (the l537 LASTSUB stall). A sub idle only because
// Kharej's sends are blocked is still the one Kharej uses: its latest
// receive is newer than the primary's.
//
// With the key on the idle rule keeps s while s received over
// l550IdleLastGap after the primary last did (Kharej's newest records came on s). It goes once the primary
// reads again (Kharej moved back), or s becomes the primary when the old one
// dies. Not for b459's heavy hedge drop.
var l550IdleLast atomic.Bool

var l550Stat struct{ idleLast, zeroLive atomic.Uint64 }

// l550IdleLastGap: s's newest record must be this much newer than the
// primary's (a quiet call's two copies of one record come ms apart).
const l550IdleLastGap = 2 * time.Second

func init() { l550IdleLast.Store(envBoolDefault("HS2_L550_IDLELAST", false)) }

// l550IdleLastLocked (m.mu held; Iran lite tick, s idle, p the primary): true keeps s.
func (m *mConn) l550IdleLastLocked(s, p *msub) bool {
	if !l550IdleLast.Load() || !m.iran || p == nil || p == s {
		return false
	}
	sr := s.lastRecv.Load()
	if sr == 0 || sr-p.lastRecv.Load() <= int64(l550IdleLastGap) {
		return false
	}
	if n := l550Stat.idleLast.Add(1); n <= 20 || n%200 == 0 {
		log.Printf("mconn l550 idlelast: idle second sub %d kept (peer sent on it after the primary; %d so far)", s.idx, n)
	}
	m.tr.ev("l550: idle second sub %d kept (peer sent on it after primary %d)", s.idx, p.idx)
	return true
}

// l550 HS2_L550_ZEROLIVE (default off, Iran; no wire change): a lite conn
// whose subs are all retired (idle closes or CLOSE-REQs in flight, link
// retires) opens a fresh sub at once instead of waiting with none.
//
// lab3 l550 d1B: from +233.5 s to +262.2 s Iran held two retired subs (37
// closing without the handshake, 38 waiting for CLOSE-ACK behind Kharej's
// 2 MB) and no live one; the lite tick has no case for 0 live subs, so
// nothing was opened and at the CLOSE-DONE the conn had 0 subs and no end
// (the l537 stall). Kharej keeps the conn (it never ends it at a clean
// close), so a join on a fresh link carries both directions on. The open
// avoids the retired subs' links; its backoff (lightRetryAt) bounds retries.
var l550ZeroLive atomic.Bool

func init() { l550ZeroLive.Store(envBoolDefault("HS2_L550_ZEROLIVE", false)) }

// l550ZeroLiveLocked (m.mu held; Iran lite tick, live empty): true when it
// started an open (or is waiting for its backoff: d > 0).
func (m *mConn) l550ZeroLiveLocked(now time.Time) (bool, time.Duration) {
	if !l550ZeroLive.Load() || !m.iran || len(m.subs) == 0 || m.ended || m.closing || m.peerFin || m.wclosed ||
		m.handshaking || m.lightOpening || m.stOpening || m.bulkOpening || m.mode != planeLight || m.wantBulk {
		return false, 0
	}
	if now.Before(m.lightRetryAt) {
		return false, m.lightRetryAt.Sub(now)
	}
	m.lightOpening = true
	avoid := make([]any, 0, len(m.subs)+len(m.deadKeys))
	for _, s := range m.subs {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	if n := l550Stat.zeroLive.Add(1); n <= 20 || n%200 == 0 {
		log.Printf("mconn l550 zerolive: %d retired subs, none live: fresh sub (%d so far)", len(m.subs), n)
	}
	m.tr.ev("l550: no live sub (%d retired): fresh sub", len(m.subs))
	go m.openLight(avoid)
	return true, 0
}
