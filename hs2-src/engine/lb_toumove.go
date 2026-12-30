package engine

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// HS2_TOU_MOVE (default on, =0 off; Iran only, no wire change): light
// connections on a plain TCP link whose path runs over UDP move into the
// carrier.
//
// The marks of lb_toulast.go keep new connections off those links. The ones
// already there (opened before via=udp, in its first seconds, or while the
// carrier was dead) stayed until they ended: lab2 stage 16, two paths 95/5,
// connections opened as the carrier came up: 27 to 34 of 40 on the two plain
// links of the small path.
//
// Only links that lose packets are left (touLossTick, either direction): off a
// clean one the move was a small loss itself (stage 16: TCP clean on the large
// path, UDP 0.5 %: p90 x1.03, one run of ten 81 -> 103 ms). Once such a link has
// had the mark for touMoveSettle and at least half of the tunnel's links are
// ones to move to, a light connection that moved bytes lately
// and has nothing but such links opens one more sub on an unmarked link (the
// dark open's way). When the peer was heard on it the plain one is given up
// through the close handshake, as rescueCutDropLocked does: the exit names its
// end offset, so no byte rides only there. Until then both carry a copy.
//   - The last sub outside the carrier is not given up: it stays as the second
//     copy an ordinary connection on UDP has on a warm link, and the new sub
//     leads. Without it (lab2 stage 18: 21 of 40 given up seconds before UDP
//     died) 25 connections had nothing but dead links and stood up to 7.9 s,
//     the other cuts 2 to 3 s.
//   - Only a sub older than the good one goes (also when lite's own second copy
//     is the good one): the copy that later opens on a warm link
//     (touLanesLocked) stays, and there is no loop.
//   - A raw connection takes lite's ordinary upgrade, past the duplication
//     budget; the rest is the same.
//   - Heavy and striped connections stay. A call gets the new sub, but its
//     subs are closed by the call rules only.
//   - touMovePerSec opens a second over the process, three tries a connection a minute.
var touMoveOn = os.Getenv("HS2_TOU_MOVE") != "0"

var touMovePerSec = int64(max(1, envIntDef("HS2_TOU_MOVE_PER_SEC", 100)))

const (
	touMoveSettle = 3 * time.Second
	touMoveGap    = 5 * time.Second  // between two tries of a connection
	touMoveBusy   = 10 * time.Second // it moved bytes within this
	touMoveTries  = 3                // within touMoveAgain
	touMoveAgain  = time.Minute
	touMoveLook   = time.Second
)

var touMoveStat struct {
	opens, raw, dropped, kept, refused atomic.Uint64
	sec, n                             atomic.Int64
}

func touMovePart() string {
	s := &touMoveStat
	return fmt.Sprintf(", users moved into the carrier: subs opened %d (raw %d), plain ones given up %d, kept as the second copy %d, put off by the rate %d",
		s.opens.Load(), s.raw.Load(), s.dropped.Load(), s.kept.Load(), s.refused.Load())
}

func touMoveAllow(now time.Time) bool {
	s, sec := &touMoveStat, now.Unix()
	if old := s.sec.Load(); old != sec && s.sec.CompareAndSwap(old, sec) {
		s.n.Store(0)
	}
	if s.n.Add(1) > touMovePerSec {
		s.refused.Add(1)
		return false
	}
	return true
}

// touMoveReadyOf (touLastTick, after the marks): half of the usable links are
// ones to move to.
func touMoveReadyOf(ls []touLastLink) bool {
	n, to := 0, 0
	for _, l := range ls {
		if l.usable {
			if n++; !l.mtr.touLast.Load() {
				to++
			}
		}
	}
	return to > 0 && 2*to >= n
}

// touMoveOff: s is on a lossy plain link that has had the mark for touMoveSettle.
func touMoveOff(s *msub, nowc int64) bool {
	mtr := touMoveMeter(s)
	return mtr != nil && !mtr.udp && mtr.touLast.Load() && mtr.touLossy.Load() && nowc-mtr.touLastAt.Load() >= int64(touMoveSettle)
}

// touMoveHook: tests give a sub's link meter, and whether there are links to move to.
var touMoveHook atomic.Pointer[func(*msub) (*linkMeter, bool)]

// touLossTick (touLoop, once a second): which marked plain links lose packets:
// what we sent again and what came out of order, touLossPct of at least
// touLossSegs segments. Once found it holds as long as the mark: users leave
// the link, so there is nothing to judge a recovery by.
func (m *LinkManager) touLossTick() {
	if touLastStat.links.Load() == 0 {
		return
	}
	var ls []*managedLink
	m.mu.RLock()
	for _, ml := range m.links {
		if ml.mtr != nil && !ml.mtr.udp && ml.link != nil && ml.link.Alive() {
			ls = append(ls, ml)
		}
	}
	m.mu.RUnlock()
	for _, ml := range ls {
		if !ml.mtr.touLast.Load() {
			ml.mtr.touLossy.Store(false)
			ml.mtr.touSegs, ml.mtr.touBad = 0, 0
		} else if !ml.mtr.touLossy.Load() {
			if st, ok := linkTCPStatsOf(ml.link); ok {
				ml.mtr.touLossNote(uint64(st.segsOut)+uint64(st.segsIn), st.retrans+uint64(st.oooIn))
			}
		}
	}
}

const (
	touLossSegs = 100
	touLossPct  = 2
)

// touLossNote: the link's counts now (all segments; those lost or out of order).
func (m *linkMeter) touLossNote(segs, bad uint64) {
	switch {
	case m.touSegs == 0 || segs < m.touSegs || bad < m.touBad:
	case segs-m.touSegs < touLossSegs:
		return
	case 100*(bad-m.touBad) >= touLossPct*(segs-m.touSegs):
		m.touLossy.Store(true)
	}
	m.touSegs, m.touBad = segs, bad
}

func touMoveMeter(s *msub) *linkMeter {
	if h := touMoveHook.Load(); h != nil {
		mtr, _ := (*h)(s)
		return mtr
	}
	return dcMeterOf(s)
}

// touMoveTo: the tunnel of s has links to move to.
func touMoveTo(s *msub) bool {
	if h := touMoveHook.Load(); h != nil {
		_, ok := (*h)(s)
		return ok
	}
	ms, ok := s.rw.(*mconnSub)
	return ok && ms.edge != nil && ms.edge.lm != nil && ms.edge.lm.touMoveReady.Load()
}

// touMoveKick (touLoop, while there are links to move to): a rescued raw
// connection has a manage loop that nothing kicks while no byte is late, so it
// sat on the plain link its rescue took for good (lab2, trace: 44 s without a
// tick). Its next tick is touMoveLocked's; the ticks go on by themselves then.
func touMoveKick(now time.Time, ready bool) {
	if touLastStat.links.Load() == 0 || !ready {
		return
	}
	nowc := ctrlNow()
	rrConns.Range(func(k, _ any) bool {
		m := k.(*mConn)
		m.mu.Lock()
		hit := m.iran && m.lite && !m.rawW.Load() && !m.lightOpening && (m.touMoveN < touMoveTries || now.Sub(m.touMoveAt) > touMoveAgain) && m.touMoveOKLocked(now)
		if hit {
			n := 0
			for _, s := range m.subs {
				if s.dead || s.retired {
					continue
				}
				if n++; !touMoveOff(s, nowc) {
					n = -1
					break
				}
			}
			hit = n > 0
		}
		m.mu.Unlock()
		if hit {
			m.kickMgr()
		}
		return true
	})
}

func (m *mConn) touMoveOKLocked(now time.Time) bool {
	return touMoveOn && touLastStat.links.Load() > 0 && m.mode == planeLight && !m.ended && !m.closing && !m.handshaking &&
		!m.peerFin && !m.wclosed && !m.heavy && !m.wantBulk && m.stN == 0 && !m.stActive && !m.stOpening
}

func (m *mConn) touMoveTryLocked(now time.Time) bool {
	if now.Sub(m.touMoveAt) > touMoveAgain {
		m.touMoveN = 0
	}
	if m.touMoveN >= touMoveTries || !m.touMoveAt.IsZero() && now.Sub(m.touMoveAt) < touMoveGap || !touMoveAllow(now) {
		return false
	}
	m.touMoveAt = now
	m.touMoveN++
	touMoveStat.opens.Add(1)
	return true
}

// touMoveRawLocked (rescueRawLocked): the raw connection upgrades past the budget.
func (m *mConn) touMoveRawLocked(now time.Time) bool {
	if !m.touMoveOKLocked(now) || m.raw1 == nil || !touMoveOff(m.raw1, ctrlNow()) || !touMoveTo(m.raw1) || !m.touMoveTryLocked(now) {
		return false
	}
	touMoveStat.raw.Add(1)
	return true
}

// touMoveLocked (Iran lite tick, under m.mu, not raw): opens the new sub, or
// gives a plain one up (true: a CLOSE-REQ was sent). d: when to look again.
func (m *mConn) touMoveLocked(live []*msub, now time.Time) (sent bool, d time.Duration) {
	if !m.touMoveOKLocked(now) || m.rawW.Load() || len(live) == 0 || len(live) > 3 {
		return false, 0
	}
	nowc := ctrlNow()
	var good, bad *msub
	busy, plain := false, 0 // plain: subs outside the carrier
	for _, s := range live {
		if s.closeHS || s.closeAfter || s.gated || s.bulk.Load() {
			return false, mLitePoll // one step at a time
		}
		busy = busy || now.Sub(monoTime(s.lastRecv.Load())) < touMoveBusy || now.Sub(s.lastPush) < touMoveBusy
		mtr := touMoveMeter(s)
		if mtr != nil && !mtr.udp {
			plain++
		}
		switch {
		case touMoveOff(s, nowc):
			if bad == nil {
				bad = s
			}
		case mtr != nil && !mtr.touLast.Load():
			good = s // the newest one
		}
	}
	if bad == nil {
		return false, 0
	}
	if good == nil {
		if !busy || len(live) > 2 || m.lightOpening || now.Before(m.lightRetryAt) {
			return false, mLitePoll
		}
		if !touMoveTo(bad) || !m.touMoveTryLocked(now) {
			return false, mLitePoll
		}
		m.lightOpening = true
		m.tr.ev("tou: only plain links of a path on UDP: open a sub off them")
		avoid := make([]any, 0, len(live)+len(m.deadKeys)+1)
		for _, s := range live {
			avoid = append(avoid, avoidKey(s.key))
		}
		avoid = l480WithLiveAlways(append(avoid, m.deadAvoidLocked()...))
		go m.l498OpenLight(avoid)
		return false, mLitePoll
	}
	// lastRecv starts at the join: heard means later than that.
	if bad.idx > good.idx || m.callOn || m.callUp || !mconnCloseHS.Load() || !subCloseHS(bad.rw) ||
		good.lastRecv.Load() <= good.l485Join || b262DarkLocked(good) || m.l568ShakyLocked(good, now) {
		return false, mLitePoll
	}
	if plain < 2 { // bad is the last one: with the carrier dead nothing would be left
		if !good.touLead {
			good.touLead = true
			touMoveStat.kept.Add(1)
			m.prefPrimary = good
			m.setPrimaryLocked()
			m.tr.ev("tou: sub %d leads, sub %d on a plain link stays as the second copy", good.idx, bad.idx)
		}
		return false, mLitePoll
	}
	touMoveStat.dropped.Add(1)
	m.prefPrimary = good
	m.closeReqLocked(bad)
	m.setPrimaryLocked()
	m.refreshLiteDualLocked()
	m.tr.ev("tou: sub %d on a plain link given up, sub %d primary", bad.idx, good.idx)
	return true, mLitePoll
}
