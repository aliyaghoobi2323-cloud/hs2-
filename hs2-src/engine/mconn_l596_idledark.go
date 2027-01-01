package engine

import (
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// l596 HS2_L596_IDLEDARK (default on since l599; both sides, no wire change).
//
// An idle connection with two subs, one on an address that went dark: the
// next message (or the reply) went as one copy on the dark sub and waited
// there for 10 s although the other sub was live (l477's open defect; lab
// l591 I1-I3: all 84 failures: 32 on Iran's side, 50 on Kharej's, 2 on both).
//
// Cause one, STICK: l480 leaves the old dark primary out of the copies until
// its link reads again and l480Hold more. That was looked at only when the
// connection sent: an idle connection's first look came with its next message,
// started the hold there, and the message went only on the sub l478 had moved
// to, however long the old link had been well. With the key, a stick not
// looked at for l480Hold whose old link read meanwhile is over: the first
// bytes after idle ride both subs.
//
// Cause two, WATCH: nobody looked again. l477's resend runs from the darkcall
// timer, and that visits rrConns only: connections with a records ring. One
// whose first sub was a hedged records sub has none (l487 found the same for
// calls and registers those alone). All 27 failures of lab l596 AD1 and BD2
// were such connections: a live target beside, the chunk kept, never visited.
// With the key a send that leaves one copy on a connection with a second live
// sub puts it on a short watch list the same timer walks:
//   - the link of the sub that took the copy has a write unanswered and read
//     nothing for max(300 ms, 3 x srtt): the bytes kept from that send on (at
//     most l477TailMax a tick, each once) go to a sub whose link read just now;
//   - l477's own rule (1 s: tail, and the primary moves) runs for it too, and
//     counts a chunk whose write is blocked behind the dead link's full
//     socket, which smux does not count as written.
//
// A connection leaves the list l596Calm after its last such send when no link
// of its is silent, and after l596Max in any case; the list holds at most
// l603Cap connections (l603_watchcap.go). The receiver drops a second copy by its offset.
var l596On atomic.Bool

// l596Dbg (HS2_L596_DBG=1, lab only): the state of a traced connection 1.3 s
// and 2.5 s after a send that a stick narrowed.
var l596Dbg = envBoolDefault("HS2_L596_DBG", false)

func init() { l596On.Store(envBoolDefault("HS2_L596_IDLEDARK", true)) }

const (
	l596ResMin = 300 * time.Millisecond
	l596Calm   = 1500 * time.Millisecond
	l596Max    = 15 * time.Second
)

var (
	l596Conns sync.Map // *mConn -> struct{}
	l596N     atomic.Int64
)

var l596Stat struct {
	stick  atomic.Uint64 // sticks over by age at the first look after idle
	watch  atomic.Uint64 // connections put on the watch list
	full   atomic.Uint64 // ... refused: the list was full
	visits atomic.Uint64
	resent atomic.Uint64 // early resends
	bytes  atomic.Uint64
}

func l596LogPart() string {
	t := &l596Stat
	return fmt.Sprintf(" · l596 idledark %v stick %d watch %d (now %d, cap %d, full %d, skip %d) visits %d resent %d (%d B)", l596On.Load(), t.stick.Load(),
		t.watch.Load(), l596N.Load(), l603Cap.Load(), t.full.Load(), l603Skip.Load(), t.visits.Load(), t.resent.Load(), t.bytes.Load())
}

// l596StickOverLocked (l480SkipSubLocked, the old link reads again and the
// hold has not started): the last look is l480Hold old, so is the hold.
func (m *mConn) l596StickOverLocked(now int64) bool {
	if !l596On.Load() || m.l596At == 0 || time.Duration(now-m.l596At) < l480Hold {
		return false
	}
	l596Stat.stick.Add(1)
	return true
}

// l596InFlight: s holds bytes the peer has not consumed, written or not.
func l596InFlight(s *msub) bool {
	return cs228InFlight(s) || l596On.Load() && s.cur != nil && s.cur.seq()
}

// l596LoneLocked (under m.mu, sendLocked): the chunk at off went out as one
// copy although m has another sub.
func (m *mConn) l596LoneLocked(off uint64) {
	if !m.callOn {
		m.l596WatchLocked(off)
	}
}

// l596WatchLocked: l596LoneLocked, a call too (l613).
func (m *mConn) l596WatchLocked(off uint64) {
	if !l596On.Load() || !darkcallOn.Load() || len(m.subs) < 2 || m.heavy || m.wantBulk || !m.anyKeepLocked() {
		return
	}
	m.l596T = ctrlNow()
	if m.l596Reg {
		return
	}
	if l596N.Load() >= l603Cap.Load() {
		l596Stat.full.Add(1)
		m.r55.watch(2)
		return
	}
	m.l596Reg, m.l596Off = true, off
	m.r55.watch(1)
	l596N.Add(1)
	l596Stat.watch.Add(1)
	l596Conns.Store(m, struct{}{})
	darkcallOnce.Do(func() { go darkcallLoop() })
}

// l596Tick (darkcallTick): the watch list.
func l596Tick(now time.Time, nowc int64) {
	switch n := l596N.Load(); {
	case n == 0:
	case n > l603Inline:
		l603Sweep(now, nowc) // l603: beside the darkcall loop, not in it
	default:
		l596Conns.Range(func(k, _ any) bool {
			k.(*mConn).l596Look(now, nowc)
			return true
		})
	}
}

func (m *mConn) l596Look(now time.Time, nowc int64) {
	m.mu.Lock()
	if !m.l596VisitLocked(now, nowc) {
		m.l596Reg = false
		m.r55.watch(3)
		l596Conns.Delete(m)
		l596N.Add(-1)
	}
	m.mu.Unlock()
}

// l596VisitLocked: one look; false: off the list.
func (m *mConn) l596VisitLocked(now time.Time, nowc int64) bool {
	since := time.Duration(nowc - m.l596T)
	if m.ended || m.closing || !l596On.Load() || since > l596Max || m.mode != planeLight || m.stN > 0 {
		return false
	}
	l596Stat.visits.Add(1)
	silent := false
	calm := l596Calm
	for _, s := range m.subs {
		if s.dead || s.retired || s.bulk.Load() {
			continue
		}
		if !l596Silent(s, nowc) {
			m.p55SlowLocked(s, now, nowc)    // HS2_P55_SLOWPAIR
			calm = max(calm, p31PairCalm(s)) // HS2_P31_PAIRWATCH
			continue
		}
		silent = true
		if l596InFlight(s) {
			m.l596ResendLocked(s, now, nowc)
		}
	}
	m.l477TailResLocked(nil, now, nowc)
	return silent || since < calm || m.l676SuspLocked()
}

// l596SilentHook: tests replace the link's silence check.
// l596Th: سکوتی که لینک s پس از آن خاموش شمرده می‌شود.
func l596Th(s *msub, mtr *linkMeter) time.Duration {
	return max(l596ResMin, 3*time.Duration(atomic.LoadInt64((*int64)(&s.subSrtt))), 3*time.Duration(mtr.rttMicros.Load())*time.Microsecond)
}

var l596SilentHook atomic.Pointer[func(*msub) bool]

// l596Silent: s's link has a write unanswered and read nothing for
// max(l596ResMin, 3 x srtt).
func l596Silent(s *msub, nowc int64) bool {
	if h := l596SilentHook.Load(); h != nil {
		return (*h)(s)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false
	}
	th := l596Th(s, mtr)
	rd, wr, ps := s.p32Marks(mtr)
	return rd != 0 && wr > rd && time.Duration(nowc-rd) >= th && time.Duration(nowc-ps) >= th
}

// l683AnyFrom: s has a sequence chunk at or past from (else l596ResendLocked has nothing to send; it is asked every
// tick for as long as the link is silent, and built and sorted the whole list each time).
func l683AnyFrom(s *msub, from uint64) bool {
	for _, r := range s.sent {
		if r.c.off >= from {
			return true
		}
	}
	at := func(c *mchunk) bool { return c.seq() && c.off >= from }
	return slices.ContainsFunc(s.q, at) || s.cur != nil && at(s.cur) || slices.ContainsFunc(s.curMore, at)
}

// l596ResendLocked: what s kept from the lone copy on goes to a live sub too.
func (m *mConn) l596ResendLocked(s *msub, now time.Time, nowc int64) {
	if !l683AnyFrom(s, max(m.l596Off, s.l596End, s.l595End)) {
		return
	}
	var b *msub
	for _, x := range m.subs {
		if l477TargetOK(x, s, nowc) && !l596Silent(x, nowc) && (b == nil || x.qBytes < b.qBytes) {
			b = x
		}
	}
	if b == nil {
		m.r55.watch(4)
		return
	}
	m.l596ResendToLocked(s, b, now, nil)
}

// l596ResendToLocked: ... به b؛ درست: چیزی رفت. take (اگر باشد) سقف کل است: نه، یعنی این نگاه چیزی نرود و نگاه بعد از نو.
func (m *mConn) l596ResendToLocked(s, b *msub, now time.Time, take func(int) bool) bool {
	cs := m.cs223SkipDelivered(fx212SkipHeld(b270SeqChunks(s, now), b), b)
	k, nb := 0, 0
	from := max(m.l596Off, s.l596End, s.l595End) // l599: an upload's bytes l595 gave to a live sub do not go twice
	for _, c := range cs {
		if c.off < from {
			continue
		}
		if k > 0 && nb+c.n > l477TailMax {
			break // the next tick takes the rest: no hole left behind l596End
		}
		cs[k] = c
		k++
		nb += c.n
	}
	if k == 0 {
		m.r55.watch(5)
		return false
	}
	if take != nil && !take(nb) {
		return false
	}
	m.r55.watch(6)
	cs = cs[:k]
	s.l596End = cs[k-1].off + uint64(max(cs[k-1].n, 1)) // a FIN has no length: once too
	pushFrontLocked(b, cs)
	l596Stat.resent.Add(1)
	l596Stat.bytes.Add(uint64(nb))
	obs.mconnDupBytes.Add(uint64(nb))
	m.tr.ev("l596: silent sub %d resent %d chunks (%d B) on sub %d", s.idx, k, nb, b.idx)
	m.sendCond.Broadcast()
	return true
}

func (m *mConn) l596DbgLocked(c *mchunk) {
	if !l596Dbg {
		return
	}
	off := c.off
	for _, d := range []time.Duration{1300 * time.Millisecond, 2500 * time.Millisecond} {
		time.AfterFunc(d, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.ended {
				return
			}
			now, nowc := time.Now(), ctrlNow()
			_, reg := rrConns.Load(m)
			o := fmt.Sprintf("off %d reg %v on %v call %v heavy %v bulk %v mode %d stN %d skip %v chk %v", off, reg, m.l477OnLocked(now), m.dcIsCallLocked(now),
				m.heavy, m.wantBulk, m.mode, m.stN, m.b296Skip(false), !m.dc.checkAt.IsZero())
			for _, s := range m.subs {
				w, k, ok := darkcallMarks(s)
				var rd, ps int64
				if mt := dcMeterOf(s); mt != nil {
					rd, ps = (nowc-mt.lastRd.Load())/1e6, (nowc-mt.pendSince.Load())/1e6
				}
				o += fmt.Sprintf(" | s%d dead %v ret %v cur %v q %d sent %d gated %v w-c %d %v rd %dms ps %dms sil %v tgt %v missEnd %d l477End %d", s.idx, s.dead, s.retired,
					s.cur != nil, len(s.q), len(s.sent), s.gated, int32(w-k), ok, rd, ps, cs226Silent(s, nowc), l477TargetOK(s, nil, nowc), s.missEnd, s.l477End)
			}
			log.Printf("l596 dbg id=%d +%v %s", m.id, d, o)
		})
	}
}
