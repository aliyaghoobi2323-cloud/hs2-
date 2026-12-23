package engine

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// l560 HS2_L560_IDLEKEEP (default on since rc15p15, =0 turns it off; Iran
// side; no wire change).
//
// Production (tunnel 1, 4.6 days): 37.9 M extra joins waited for a pick slot
// (b457), in waves of ~0.8 x the open connections. Cause: an idle lite
// connection passes the "small" rule (0 bytes <= mDupMaxRate), so it opens a
// second sub, closes it after mLiteIdle idle and asks again a second later,
// for as long as it lives. The process-wide duplication cap (liteBud) then
// lines the connections up: while capped every idle one is refused each
// second, and the second the cap lifts all of them join at once.
//
// With the key an idle second sub that is still good is kept instead of
// closed, while the whole connection is idle: no close, no new join, and the
// connection has its second path all the time rather than between closes. It
// is closed by the old rule when its link retires, is lowered, dark or of an
// old generation, when only this sub is idle (one-copy traffic on the
// primary), when the process drains, and after l560KeepMax (+ up to 25 %, by
// connection id, so that these closes are spread too).
//
// A kept sub must not add duplicates past the budget: when the connection
// moves bytes again while the budget is capped, the kept sub is closed (the
// connection is then single, as it is today in that state) unless it is a
// call or its primary is on a lowered path.
//
// The counters (idle joins asked, refused by the cap) run with the key off
// too: the "l560:" line, every 30 s while one moved.
var (
	l560On      atomic.Bool
	l560KeepMax = 10 * time.Minute
)

var l560Stat struct {
	idleAsk atomic.Uint64 // second subs asked for by a connection that moved no byte in its last sample
	liveAsk atomic.Uint64 // ... by one that did
	idleCap atomic.Uint64 // idle connections refused by the duplication cap (per look, every second)
	liveCap atomic.Uint64
	idleEnd atomic.Uint64 // idle second subs closed
	kept    atomic.Uint64 // idle second subs kept past mLiteIdle (once per idle stretch)
	keptBud atomic.Uint64 // kept subs closed at the first bytes: the budget was capped
}

func init() {
	l560On.Store(envBoolDefault("HS2_L560_IDLEKEEP", true))
	if v := envIntDefault("HS2_L560_KEEP_S", 0); v > 0 {
		l560KeepMax = time.Duration(v) * time.Second
	}
	go l560LogLoop()
}

// l560AskLocked (m.mu held): a lite upgrade was asked for (ok) or refused by
// the duplication cap; m.l560Idle is the last sample's verdict.
func (m *mConn) l560AskLocked(ok bool) {
	switch {
	case ok && m.l560Idle:
		l560Stat.idleAsk.Add(1)
	case ok:
		l560Stat.liveAsk.Add(1)
	case m.l560Idle:
		l560Stat.idleCap.Add(1)
	default:
		l560Stat.liveCap.Add(1)
	}
}

func l560IdleFor(s *msub, now time.Time) time.Duration {
	last := s.lastPush
	if r := monoTime(s.lastRecv.Load()); r.After(last) {
		last = r
	}
	return now.Sub(last)
}

// l560KeepLocked (m.mu held; the Iran lite tick, s idle for its limit, p the
// primary): true keeps s.
func (m *mConn) l560KeepLocked(s, p *msub, now time.Time) bool {
	if !l560On.Load() || !m.iran || p == nil || p == s || p.dead || s.dead ||
		s == m.hedgeSub.Load() && (m.h3Heavy || m.hedgeBulkyLocked()) ||
		!mconnCloseHS.Load() || !subCloseHS(s.rw) || ZDUDraining() ||
		b262DarkLocked(s) {
		return false
	}
	held := l568On.Load() && rescueCutKey(s.key) && !rescueLowKey(p.key) // HS2_L568_CUTLOOP: the cut drop holds it or gives it up
	// (held: also beside a primary not idle that long, one joined 7 s ago when
	// the paths went bad: lab, 2589 of 3000 idle connections lost their copy so)
	if !held && (l560IdleFor(p, now) < mLiteIdle || rescueLowKey(s.key) && !l568On.Load() || l560LinkGoing(s)) {
		return false
	}
	lim := l560KeepMax + time.Duration(m.id%256)*l560KeepMax/1024
	if !held && l560IdleFor(s, now) >= lim { // a held one: no join would follow
		return false
	}
	if !s.l560Kept {
		s.l560Kept = true
		l560Stat.kept.Add(1)
		if rescueLowKey(s.key) {
			l568Stat.kept.Add(1) // HS2_L568_CUTLOOP
		}
		m.tr.ev("l560: idle second sub %d kept", s.idx)
	}
	return true
}

// l560ResumeLocked (m.mu held; s not idle for its limit): a kept sub whose
// connection moves bytes again; true: close it (the budget is capped).
func (m *mConn) l560ResumeLocked(s, p *msub, now time.Time) bool {
	if !s.l560Kept {
		return false
	}
	s.l560Kept = false
	if m.callOn || m.callUp || p == nil || rescueLowKey(p.key) || b262DarkLocked(p) || m.l568ShakyLocked(p, now) ||
		!mconnCloseHS.Load() || !subCloseHS(s.rw) || !liteBud.capped(now.Unix()) {
		return false
	}
	if l568On.Load() && rescueCutKey(s.key) {
		return false // HS2_L568_CUTLOOP: held; l568HoldLocked gives it up if the bytes go on
	}
	if at := m.b458LatAt.Load(); at != 0 && now.Sub(monoTime(at)) < callRescueTTL {
		return false // latency class (b458)
	}
	l560Stat.keptBud.Add(1)
	m.l568GaveLocked(s, p)
	m.tr.ev("l560: kept sub %d closed: bytes again, budget capped", s.idx)
	return true
}

// l560LinkGoing: s's link takes no new users (retiring, draining, degraded,
// suspect or of an old generation): an idle sub must not hold it.
func l560LinkGoing(s *msub) bool {
	ms, ok := s.rw.(*mconnSub)
	if !ok || ms.edge == nil || ms.edge.lm == nil {
		return false
	}
	set := ms.edge.lm.l560Going.Load()
	l, ok := s.key.(Link)
	return ok && set != nil && (*set)[l]
}

// l560NoteLinksLocked (drainTick, every 2 s, under m.mu).
func (m *LinkManager) l560NoteLinksLocked() {
	if !l560On.Load() {
		return
	}
	var set map[Link]bool
	for _, ml := range m.links {
		if ml.retiring || ml.draining || ml.degraded || ml.suspect || ml.zduOld {
			if set == nil {
				set = make(map[Link]bool)
			}
			set[ml.link] = true
		}
	}
	m.l560Going.Store(&set)
}

var l560LogOnce sync.Once

func l560LogLoop() {
	l560LogOnce.Do(func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		var last uint64
		for range t.C {
			s := &l560Stat
			v := s.idleAsk.Load() + s.liveAsk.Load() + s.idleCap.Load() + s.liveCap.Load() + s.idleEnd.Load() + s.kept.Load() + s.keptBud.Load()
			if v == last {
				continue
			}
			last = v
			log.Printf("l560: second sub asked idle=%d live=%d · capped looks idle=%d live=%d · idle closes=%d · keep on=%v kept=%d budget-closed=%d · joins peak/s=%d",
				s.idleAsk.Load(), s.liveAsk.Load(), s.idleCap.Load(), s.liveCap.Load(), s.idleEnd.Load(), l560On.Load(), s.kept.Load(), s.keptBud.Load(), l568JoinPeak())
		}
	})
}

// l560EndDbgLocked (HS2_B462_DBG=1, lab only, log lines only): the state of a
// connection that ends with "every sub died" from s's death.
func (m *mConn) l560EndDbgLocked(s *msub, cause error, why string) {
	if !b462Dbg || b462DbgN.Add(1) > b462DbgMax {
		return
	}
	r1 := "none"
	if m.raw1 != nil {
		r1 = "live"
		if s == m.raw1 {
			r1 = "this"
		} else if m.raw1.dead {
			r1 = "dead"
		}
	}
	log.Printf("l560 end: %s iran=%v id=%x sub=%d cause=%v raw=%v/%v raw1=%s handshaking=%v retired=%v closeHS=%v kept=%v subs=%d opening=%v l511=%v sent=%d recvd=%d silent=%v",
		why, m.iran, m.id&0xffffff, s.idx, cause, m.rawW.Load(), m.rawR.Load(), r1, m.handshaking, s.retired, s.closeHS, s.l560Kept,
		len(m.subs), m.lightOpening, !m.l511At.IsZero(), m.sendOff, m.rawRecvd.Load(), l511Silent(s, ctrlNow()))
	if e := m.l560End; e != nil {
		log.Printf("l560 end2: id=%x last idle close %d ms ago: sub=%d its link silent=%v, primary %d link silent=%v",
			m.id&0xffffff, time.Since(e.at).Milliseconds(), e.sub, e.subSil, e.prim, e.primSil)
	}
}

type l560IdleEnd struct {
	at              time.Time
	sub, prim       int
	subSil, primSil bool
}

// l560NoteIdleEndLocked (HS2_B462_DBG=1 only): s is being closed as idle.
func (m *mConn) l560NoteIdleEndLocked(s, p *msub, now time.Time) {
	if !b462Dbg || p == nil {
		return
	}
	c := ctrlNow()
	m.l560End = &l560IdleEnd{at: now, sub: s.idx, prim: p.idx, subSil: l511Silent(s, c), primSil: l511Silent(p, c)}
}
