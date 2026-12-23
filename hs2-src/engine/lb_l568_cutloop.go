package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l568 HS2_L568_CUTLOOP (default on since rc15p16, =0 turns it off; Iran
// side; no wire change).
//
// Production (tunnel 1, 2026-12-22 night): with seven of the eight Iran IPs
// cut and nearly every primary on the eighth, rescue-cut gave up ~280,000
// subs per 10 minutes and as many joins put each replacement on a cut link
// again. Unmarked links were free the whole time, all on the primary's own
// Iran IP: l517 CALLDIV leaves that IP out in its first step, and the
// skip-cut pass (b340) runs INSIDE each step, so the first step falls back to
// a cut link on another IP and the last step, which allows the primary's IP,
// never runs.
//
// Tried and dropped: taking those free links (the skip-cut pass outside the
// l517 steps). It ends the loop too, but puts both copies of every connection
// on the one good IP: lab, that IP dark for 20 s: 1570 call answers over
// 500 ms (26 without) and 238 broken light connections (40).
//
// With the key:
//   - the bad copy stays (as it does today during the per-connection backoff)
//     while no link neither lowered nor cut, off both IPs of the good copy
//     (as l517 will ask), would take its replacement. "Not lowered": a cut
//     path with no reading for 30 s is probed — unmarked for 2-20 s, still
//     lowered — and cut again;
//   - a held bad copy is never the primary (l568PrimaryLocked);
//   - the exit cannot be told which sub is the primary, so a connection past
//     the duplicating rate in either direction (one copy a chunk) gives its
//     bad copy up at once, as today; calls copy all the time and are held;
//   - a bad copy whose link is going (retiring, draining) is given up too,
//     spread over l568GoSpread, calls apart: CUT_DRAIN force-closes the first
//     subs left there after cutDrainForce, and a held copy keeps the link up
//     and so its replacement on a good path away (lab: 24 links on the good
//     IP against 40). It may be replaced at once, as today: on a cut path's
//     serving link at worst, once per link retired;
//   - no copy is closed while the good one's link is silent or was within
//     l568Settle (l568ShakyLocked): lab, a trace with the key off: the good
//     IP dark for 20 s, back, its link read once more, the drop closed the
//     copy that had carried the connection, and 90 ms later the good one's
//     link timed out: "every sub died";
//   - while the duplication budget is capped a connection that has moved bytes
//     for mLiteIdle on end gives its bad copy up (calls and the latency class
//     apart): held, these copies alone kept the budget capped (lab: abroad CPU
//     113 -> 148 %). One in l568BudTurns a second, so that the drops stop near
//     the cap instead of taking every copy. An idle connection's copy costs
//     nothing and stays, also at its next few bytes (l560ResumeLocked): given
//     up, 10 of 3000 idle connections broke with the good IP dark for 20 s;
//   - after a drop for the budget or the rate the next copy goes only on a
//     good link (l568WaitLocked), when the budget allows, and at the cut
//     bound, so a path back brings no wave;
//   - l560 IDLEKEEP keeps an idle second sub on a cut link too: moving it is
//     the rescue's business, not the idle close's.
//
// When the paths recover the held copies are simply good again: no close, no
// join. When only some do, the drops keep their bound (rescueCutPerSec).
var l568On atomic.Bool

func init() { l568On.Store(envBoolDefault("HS2_L568_CUTLOOP", true)) }

var l568Stat struct {
	noLink atomic.Int64 // cut drops held: no good link for the replacement (per look)
	going  atomic.Int64 // copies given up because their link is going
	grown  atomic.Int64 // ... because the connection sends one copy now
	prim   atomic.Int64 // primaries moved off a held copy
	budget atomic.Int64 // ... because the duplication budget is capped
	shaky  atomic.Int64 // closes put off: the good copy's link silent lately (per look)
	wait   atomic.Int64 // replacements put off: no good link, or the bound (per look)
	kept   atomic.Int64 // idle subs kept on a lowered or cut link (per idle stretch)
}

func l568LogPart() string {
	if !l568On.Load() {
		return ""
	}
	return fmt.Sprintf("; l568 drops held: no good link on other IPs %d; given up: link going %d, one copy %d, budget %d; primary moved %d; good copy silent lately %d; replacements put off %d; idle kept on marked links %d",
		l568Stat.noLink.Load(), l568Stat.going.Load(), l568Stat.grown.Load(), l568Stat.budget.Load(), l568Stat.prim.Load(), l568Stat.shaky.Load(), l568Stat.wait.Load(), l568Stat.kept.Load())
}

// l568GoSpread: the bad copies on a link going are given up over this long
// (by connection id), under cutDrainForce.
var l568GoSpread = 40 * time.Second

// l568Link: a link neither lowered nor cut that takes new subs.
type l568Link struct {
	link       Link
	host, peer string // its Iran and Kharej IP
	inst       zduInst
}

// l568Pool: the pool while some link is cut.
type l568Pool struct {
	good  []l568Link
	going map[Link]bool // retiring or draining (not l560Going: that has the degraded ones, most cut links)
}

// l568NoteLocked (steering tick, under m.mu, after the cut marks are set):
// nil while no link is cut.
func (m *LinkManager) l568NoteLocked() {
	if !l568On.Load() || rescueCutCount.Load() == 0 {
		m.l568View.Store(nil)
		return
	}
	pool := m.exitInfo.Load()
	v := l568Pool{going: map[Link]bool{}}
	for _, ml := range m.links {
		if ml.retiring || ml.draining {
			v.going[ml.link] = true
			continue
		}
		if ml.up() && m.infoReadyLocked(ml) && linkMConn(ml, pool) && !rescueLowKey(ml.link) && !rescueCutKey(ml.link) {
			p := mlPath(ml)
			v.good = append(v.good, l568Link{ml.link, pathHost(p), pathPeer(p), linkZDUInst(ml.link)})
		}
	}
	m.l568View.Store(&v)
}

func l568View(s *msub) (*mconnEdge, *l568Pool) {
	ms, ok := s.rw.(*mconnSub)
	if !ok || ms.edge == nil || ms.edge.lm == nil {
		return nil, nil
	}
	return ms.edge, ms.edge.lm.l568View.Load()
}

func l568LinkGoing(s *msub) bool {
	_, v := l568View(s)
	l, ok := s.key.(Link)
	return ok && v != nil && v.going[l]
}

// l568Settle: how long a link must have been heard without a silence before
// the other copy is closed on its word.
var l568Settle = 10 * time.Second

// l568ShakyLocked (each lite tick of a dual, m.mu held): s's link is silent
// (l511Silent: 3 s, so no tick misses it) or was within l568Settle.
func (m *mConn) l568ShakyLocked(s *msub, now time.Time) bool {
	if !l568On.Load() || s == nil {
		return false
	}
	if b262DarkLocked(s) || l511Silent(s, ctrlNow()) {
		s.l568Sil = now
	}
	if s.l568Sil.IsZero() || now.Sub(s.l568Sil) >= l568Settle {
		return false
	}
	l568Stat.shaky.Add(1)
	return true
}

// l568PrimaryLocked (rescueCutDropLocked, before every reason to wait, m.mu
// held): the primary is not a sub on a cut path while good is there.
func (m *mConn) l568PrimaryLocked(good *msub) {
	if p := m.primary.Load(); !l568On.Load() || p == nil || p == good || !rescueCutKey(p.key) ||
		b262DarkLocked(good) || good == m.l480Old {
		return
	}
	m.prefPrimary = good
	m.setPrimaryLocked()
	l568Stat.prim.Add(1)
	m.tr.ev("l568: primary off the held copy, sub %d now", good.idx)
}

// l568OneCopyLocked: a direction is past the duplicating rate (sampled once a
// second or slower), and the connection is no call.
func (m *mConn) l568OneCopyLocked(now time.Time) bool {
	r := &m.r
	r.mu.Lock()
	recvd := r.next
	r.mu.Unlock()
	if w := now.Sub(m.l568At); w >= mLitePoll {
		m.l568Down = !m.l568At.IsZero() && w < time.Minute &&
			float64(recvd-m.l568Recvd) > float64(mDupMaxRate)*w.Seconds()
		m.l568At, m.l568Recvd = now, recvd
	}
	return !m.callOn && !m.callUp && (m.dupOff || m.l568Down)
}

// l568HoldLocked (rescueCutDropLocked, m.mu held): true: the bad copy stays.
func (m *mConn) l568HoldLocked(good, bad *msub, live []*msub, now time.Time) bool {
	if !l568On.Load() {
		return false
	}
	if m.l568CanMoveLocked(good, live) {
		// no wait after it: with the IPs cut one after the other the good link
		// is often gone a second later (lab: 2400 of 3766 connections then
		// stayed single for the whole episode)
		m.l568Gave = false
		return false
	}
	if m.l568OneCopyLocked(now) {
		m.l568Gave = true
		l568Stat.grown.Add(1)
		return false
	}
	if m.l568BusyLocked(good, now) && !m.callOn && !m.callUp && !m.l568LatLocked(now) &&
		(uint64(now.Unix())+m.id)%l568BudTurns == 0 && liteBud.capped(now.Unix()) {
		m.l568Gave = true
		l568Stat.budget.Add(1)
		return false
	}
	if l568LinkGoing(bad) && !m.callOn && !m.callUp {
		if m.l568GoSub != bad {
			m.l568GoSub, m.l568GoAt = bad, now.Add(time.Duration(m.id%256)*l568GoSpread/256)
		}
		if !now.Before(m.l568GoAt) {
			m.l568Gave = false
			l568Stat.going.Add(1)
			return false
		}
	}
	l568Stat.noLink.Add(1)
	return true
}

// l568GaveLocked: the idle rules close s, a copy on a cut path beside a good
// primary.
func (m *mConn) l568GaveLocked(s, p *msub) {
	if l568On.Load() && p != nil && p != s && rescueCutKey(s.key) && !rescueLowKey(p.key) {
		m.l568Gave = true
	}
}

const l568BudTurns = 16

// l568BusyLocked (l568HoldLocked, each tick): bytes moved, with no pause over
// 3 s, for mLiteIdle.
func (m *mConn) l568BusyLocked(good *msub, now time.Time) bool {
	if l560IdleFor(good, now) >= 2*mLitePoll {
		return false
	}
	if now.Sub(m.l568MvAt) > 3*mLitePoll {
		m.l568Mv = now
	}
	m.l568MvAt = now
	return now.Sub(m.l568Mv) >= mLiteIdle
}

// l568LatLocked: the latency class (b458), as l560ResumeLocked.
func (m *mConn) l568LatLocked(now time.Time) bool {
	at := m.b458LatAt.Load()
	return at != 0 && now.Sub(monoTime(at)) < callRescueTTL
}

// l568WaitLocked (the tick, one live sub, a second one wanted, the budget
// allows it): true: not now. Only for a connection that gave a copy up, and
// not for a call.
func (m *mConn) l568WaitLocked(live *msub, now time.Time) bool {
	if !m.l568Gave || !l568On.Load() || m.callUp || m.callOn || rescueLowKey(live.key) {
		return false
	}
	if !m.l568CanMoveLocked(live, []*msub{live}) || !rescueCutAllow(now) {
		l568Stat.wait.Add(1)
		return true
	}
	m.l568Gave = false
	return false
}

// l568CanMoveLocked: a link of the view other than the conn's own would take a
// new copy. Unknown (no link cut): true.
func (m *mConn) l568CanMoveLocked(good *msub, live []*msub) bool {
	e, v := l568View(good)
	if v == nil {
		return true
	}
	pin := e.zduPin.Load()
	gl, _ := good.key.(Link)
	gp := l508LinkPath(gl)
	gh, gk := pathHost(gp), pathPeer(gp)
	apart := gp != "" && l517Div.Load()
next:
	for i := range v.good {
		x := &v.good[i]
		if pin != nil && zduOn.Load() && x.inst != *pin {
			continue
		}
		if apart && (x.host == gh || x.peer == gk) {
			continue
		}
		for _, s := range live {
			if s.key == any(x.link) {
				continue next
			}
		}
		return true
	}
	return false
}

// l568Join: extra subs joined in the current second and the most in one second
// since the last "l560:" line (both keys: the join waves, 30 s apart).
var l568Join struct{ sec, n, peak atomic.Int64 }

func l568JoinNote(sec int64) {
	j := &l568Join
	if o := j.sec.Load(); o != sec && j.sec.CompareAndSwap(o, sec) {
		j.n.Store(0)
	}
	n := j.n.Add(1)
	for {
		p := j.peak.Load()
		if n <= p || j.peak.CompareAndSwap(p, n) {
			return
		}
	}
}

func l568JoinPeak() int64 { return l568Join.peak.Swap(0) }
