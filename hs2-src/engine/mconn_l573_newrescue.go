package engine

import (
	"log"
	"os"
	"slices"
	"sync/atomic"
	"time"
)

// l573 HS2_L573_NEWRESCUE (default on since rc15p18; Iran only, no wire change).
//
// While the duplication budget is capped (liteBud: nearly always, on a night
// with most Iran IPs cut) a new light connection gets no hedge and a raw
// first sub (hedgeWantRecords). A raw connection has no manager, so none of
// the rescues of a connection without an answer (l501, l502, b449's dark
// open) looks at it, and its upgrade is refused by the same cap. Its own
// rescue (er91 RESCUE) waits for the whole path to be judged silent or for
// the link to be closed as dead. When the one good Iran IP went dark,
// connections opened on it in the first second or two waited 7 to 9 s, or
// for the user to give up. Gate rc15p16 D5, probe opened 23:31:55.08:
// "upgrade refused (duplication cap)" at 1.2, 2.2 and 4.0 s, the user gone
// at 5.0 s.
//
// A rescue that did open a sub lost it again: with the good IP dark every
// live link sits on a cut path, and rescueCutDropLocked gave the only live
// sub up (1 to 250 ms after it joined) for the dark one, whose path is not
// marked yet (same run, conn opened 23:31:56.24, three times in a row).
//
// With the key:
//   - a raw connection that sent its request, read nothing for l573After and
//     whose link is silent with a write pending goes through RESCUE at once
//     (rescueStart, role 4: the exit joins it to the connection it knows or
//     opens it, so the destination is dialled once; both ends resend from
//     their rings). The budget does
//     not hold it; l573Rate a second for the process does (more with many connections: l573PerSec). A slow origin
//     behind a link that reads opens nothing;
//   - RESCUE and its retry leave out the whole Iran IP they come from
//     (l573OffIP), and a new first sub a path that stalled (l573FirstPick);
//   - a sub on a cut path is not given up while nothing was received or
//     while the other sub's link is silent.
//
// v1 of this key opened such connections with a records first sub and the
// hedge machinery instead. Lab l573 O2: 7 idle connections reset ("every sub
// died") against 0; likely, not proven, because a records connection with one
// sub has no RESCUE later in its life.
var l573On atomic.Bool

var (
	l573After = 300 * time.Millisecond
	l573Rate  = int64(300)
	l573Div   = int64(13)
)

const (
	l573Slow  = 250 * time.Millisecond // the link: this long silent with a write pending
	l573Until = 1500 * time.Millisecond
	l573Poll  = 100 * time.Millisecond
)

// l573LabCap (HS2_L573_LABCAP=1, lab only, never in production): the budget
// always reads as capped, the state production is in on a bad night; the lab's
// load toggles it, so the dark second fell in an open budget in some runs.
var l573LabCap = envBoolDefault("HS2_L573_LABCAP", false)

// l573ScopeNew (HS2_L573_SCOPE=new, lab ablation; default all): the rescues of
// connections that already received bytes run as without the key.
var l573ScopeNew = os.Getenv("HS2_L573_SCOPE") == "new"

func init() {
	if envBoolDefault("HS2_L573_BUDLOG", false) { // lab only: the budget's state, twice a second
		go func() {
			for now := range time.Tick(500 * time.Millisecond) {
				log.Printf("l573 budget: capped=%v", liteBud.capped(now.Unix()))
			}
		}()
	}
	l573After = time.Duration(envIntDef("HS2_L573_MS", 300)) * time.Millisecond
	l573Rate = int64(envIntDef("HS2_L573_RATE", 300))
	l573Div = int64(envIntDef("HS2_L573_DIV", 13))
	l573On.Store(envBoolDefault("HS2_L573_NEWRESCUE", true))
	if l573On.Load() {
		log.Printf("l573 newrescue: on, after %v, at most %d/s", l573After, l573Rate)
	}
}

var l573Stat struct {
	looked  atomic.Uint64 // raw connections without an answer after l573After
	opens   atomic.Uint64 // of them rescued
	held    atomic.Uint64 // looks refused by the rate bound
	moved   atomic.Uint64 // first subs moved off a stalled path
	plain   atomic.Uint64 // rescues placed on a cut path: no unmarked link off the dark IP
	cutHeld atomic.Uint64 // looks that kept the live sub on a cut path
}

var l573Sec, l573N, l573LogAt atomic.Int64

// l573PerSec: the rescues a second a bound of base allows: base, or one for
// each l573Div (HS2_L573_DIV, 0 = never) open connections when that is more.
// A fixed 300/s serves the 3.8k connections of the lab in seconds; the same
// dark IP under 60k would take minutes, past every user's patience. The
// marked opens of live connections (openLight) are not bounded at all and
// peak at about a third of the connections a second there.
func l573PerSec(base int64) int64 {
	if !l573On.Load() || l573Div <= 0 || base <= 0 {
		return base
	}
	return max(base, mconnStat.open.Load()/l573Div)
}

// l573Take: one rescue under the process-wide rate.
func l573Take(now time.Time) bool {
	sec := now.Unix()
	if o := l573Sec.Load(); l587NewSec(o, sec) && l573Sec.CompareAndSwap(o, sec) {
		l573N.Store(0)
	}
	if l573N.Add(1) > l573PerSec(l573Rate) || !l578Take(now, l578New) { // one bound with er92's
		l573Stat.held.Add(1)
		return false
	}
	return true
}

func l573Log(now time.Time) {
	n := now.Unix()
	if o := l573LogAt.Load(); n-o < 10 || !l573LogAt.CompareAndSwap(o, n) {
		return
	}
	s := &l573Stat
	log.Printf("l573 newrescue: raw conns unanswered after %v %d, rescued %d, rate-held %d; first subs moved off a stalled path %d; rescues sent to a cut path %d; live subs kept on a cut path %d; first subs moved off a link that never read %d",
		l573After, s.looked.Load(), s.opens.Load(), s.held.Load(), s.moved.Load(), s.plain.Load(), s.cutHeld.Load(), l591Moved.Load())
}

// l573SilHook: tests replace the link check.
var l573SilHook atomic.Pointer[func(*msub) bool]

// l573Silent: s's link has a write pending and read nothing for l573Slow.
func l573Silent(s *msub, nowc int64) bool {
	if h := l573SilHook.Load(); h != nil {
		return (*h)(s)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false
	}
	rd, wr, ps := mtr.lastRd.Load(), mtr.lastWr.Load(), mtr.pendSince.Load()
	return rd != 0 && wr > rd && time.Duration(nowc-rd) >= l573Slow && time.Duration(nowc-ps) >= l573Slow
}

// l573Arm (newMConnIran, a raw connection that keeps a ring): the first look.
func (m *mConn) l573Arm() {
	if l573On.Load() {
		time.AfterFunc(l573After, func() { m.l573Look(true) })
	}
}

// l573Look (timer): rescue the connection, look again, or be done.
func (m *mConn) l573Look(first bool) {
	if m.rawRecvd.Load() != 0 || !m.rawW.Load() {
		return
	}
	now := time.Now()
	if first {
		l573Stat.looked.Add(1)
		l573Log(now)
	}
	m.mu.Lock()
	age := now.Sub(m.rawBorn)
	if m.ended || m.closing || m.raw1 == nil || age > l573Until {
		m.mu.Unlock()
		return
	}
	// 3 x srtt: a far exit answers later than l573After
	if !m.rescueEligibleLocked(now) || age < min(3*m.raw1.subSrtt, l573Until) || !l573Silent(m.raw1, ctrlNow()) || !l573Take(now) {
		m.mu.Unlock()
		time.AfterFunc(l573Poll, func() { m.l573Look(false) })
		return
	}
	m.lightOpening = true
	m.tr.ev("l573: nothing received %v after open, link silent: RESCUE now", age.Round(time.Millisecond))
	m.mu.Unlock()
	l573Stat.opens.Add(1)
	if m.rescueStart() { // in the timer's own goroutine
		time.AfterFunc(l573Poll, func() { m.l573Look(false) }) // l590: no link heard yet, until l573Until
	}
}

// l573OffIP (rescueStart, rescueRetry, rrStart; no lock held): avoid plus every
// link on the Iran IP of the subs with these keys, unless the pool has no
// other link. Lab l573 D3: with every other IP cut, the marks' picks fell back
// to the one unmarked IP: RESCUE and its only retry both landed on the dark IP
// they were leaving. E1: with that IP left out, the marks (a call's "fresh and
// unmarked link or none") found nothing for mconnNextWait and the rescue
// failed. So when the other IPs have only cut or lowered links, the marks go
// and the plain pick takes one that read just now (l480LiveMark).
func (m *mConn) l573OffIP(avoid []any, keys ...any) []any {
	if !l573On.Load() || l573ScopeNew && m.l573Recvd() {
		return avoid
	}
	var lm *LinkManager
	m.mu.Lock()
	for _, s := range append([]*msub{m.raw1}, m.subs...) {
		if s == nil {
			continue
		}
		if ms, ok := s.rw.(*mconnSub); ok && ms.edge != nil && ms.edge.lm != nil {
			lm = ms.edge.lm
			break
		}
	}
	m.mu.Unlock()
	if lm == nil {
		return avoid
	}
	return lm.l573OffIP(avoid, keys)
}

func (m *LinkManager) l573OffIP(avoid, keys []any) []any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	hosts := map[string]bool{}
	for _, ml := range m.links {
		if p := mlPath(ml); p != "" && avoided(ml.link, keys) {
			hosts[pathHost(p)] = true
		}
	}
	for _, k := range keys { // a link already out of the pool
		if l, ok := k.(Link); ok {
			if mtr := linkMeterOf(l); mtr != nil && mtr.path != "" {
				hosts[pathHost(mtr.path)] = true
			}
		}
	}
	out, other, good := avoid[:len(avoid):len(avoid)], false, false
	for _, ml := range m.links {
		if hosts[pathHost(mlPath(ml))] {
			out = append(out, avoidKey(ml.link))
		} else if ml.aliveCheap() && !b399Stalled(ml) {
			other = true
			good = good || ml.up() && !rescueCutKey(ml.link) && !rescueLowKey(ml.link)
		}
	}
	if !other {
		return avoid
	}
	if !good {
		out = slices.DeleteFunc(out, func(a any) bool {
			switch a.(type) {
			case callStuckMark, rescueJoinMark, l480LiveMark:
				return true
			}
			return false
		})
		out = append(out, l480LiveMark{})
		l573Stat.plain.Add(1)
	}
	return out
}

// l573FirstPick (pickFirstLite): a first sub picked on a path that stalled
// just now (b399) moves to a link of another path. With every other IP cut the
// pick's order puts a stalled path level with the cut ones, and an idle link
// of it owes no answer, so l480's look at the link itself lets it pass.
func (e *mconnEdge) l573FirstPick(l Link, rel func()) (Link, func()) {
	if !l573On.Load() {
		return l, rel
	}
	var skip, stalled []Link
	hit, was, dark := false, false, false // was: l never read (l591); dark: its path stalled
	e.lm.mu.RLock()
	for _, ml := range e.lm.links {
		unread, st := l591Unread(ml), b399Stalled(ml)
		if st {
			stalled = append(stalled, ml.link)
		}
		if unread || st {
			skip = append(skip, ml.link)
			if ml.link == l {
				hit, was, dark = true, unread, st
			}
		}
	}
	e.lm.mu.RUnlock()
	if !hit {
		return l, rel
	}
	skip = append(skip, e.failed...)
	if was { // l480FirstPick left the silent links for l: not back to them
		skip = append(skip, e.lm.l480SilentLinks(skip)...)
	}
	ol, orel, ok := e.lm.pickSkip(skip)
	if !ok && dark { // l591: only links that never read are left: still better than a stalled path
		was = false
		ol, orel, ok = e.lm.pickSkip(append(stalled, e.failed...))
	}
	if !ok {
		return l, rel
	}
	rel()
	if was {
		l591Moved.Add(1)
	} else {
		l573Stat.moved.Add(1)
	}
	return ol, orel
}

// l573Recvd: the peer's bytes have come (raw or records).
func (m *mConn) l573Recvd() bool {
	r := &m.r
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next != 0 || m.rawRecvd.Load() != 0
}

// l573KeepCutLocked (rescueCutDropLocked): the sub on a cut path stays: the
// good one has brought nothing yet (l578: for l578KeepFor at most, while its
// link is not silent), or its link is silent.
func (m *mConn) l573KeepCutLocked(good *msub) bool {
	if !l573On.Load() {
		return false
	}
	if m.l573Recvd() {
		if l573ScopeNew || !l573Silent(good, ctrlNow()) {
			return false
		}
	} else if l578KeepOver(good, ctrlNow()) { // l578 (mconn_l578_upgrescue.go)
		return false
	}
	l573Stat.cutHeld.Add(1)
	return true
}
