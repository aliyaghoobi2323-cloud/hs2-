package engine

import (
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// l595 HS2_L595_UPKEEP (default on since l599; Iran side, the sender of an upload; no wire change).
//
// Lab1 l595, rc15p19, 60 uploads, seven of eight Iran IPs cut for 30 s: 35 to
// 45 uploads a run never finished or were reset, and up to 4 MB stayed on the
// dark link. 183 of the 186 uploads traced had opened with a hedge (records
// first): such a conn has no records ring (rscCap false), so it is not in
// rrConns and darkcall never looks at it. The trace of one: primary 0 dark
// from 16.1 s, sub 2 live beside it, 260 segments lost on sub 0, and every
// later byte still written to sub 0 until the user gave up. Where b449's dark
// open made a fresh sub the primary, the bytes before it stayed on the dark
// one (the reader: "gap opens at 73754"). Past 256 KB sent (subResendScope)
// nothing was kept either, so the dead sub's end reset the conn.
//
// With the key on, for a lite, non-call, non-striped conn on Iran that sent
// more than l595From bytes:
//
//   - its written chunks stay kept past the scope until the peer consumed them
//     (the KEEPSTALL marks), at most l595ConnMax per conn and l595Max for the
//     process, which is not the small conns' budget (subKeepGlobalMax);
//
//   - every l595Every, a sub whose link is dark (nothing read for
//     darkcallAfter with a write pending, and TCP heard no ACK at all for as
//     long with segments in flight: a lossy link still gets ACKs) gives its
//     kept chunks to a live sub, once each, and loses the primary role.
//
//   - with no live sub for l595OpenWait, a further sub is opened as l511 does
//     (on a link that read just now), beside b449's open that may be pending:
//     those took 5 s in the lab (two tries of 2 s, then l511). At most one per
//     l595OpenGap per conn, l595PerSec for the process;
//
//   - an upload stripe (stN > 0) is visited too: a stripe keeps its chunks but
//     a dark sub gave them up only when its socket timed out, 21 s later.
//
// The receiver drops what it has by offset.
var l595On atomic.Bool

var l595Max atomic.Int64

const (
	l595From    = 32 << 10
	l595ConnMax = 4 << 20 // smux's window: no more can be unconsumed on one sub
	l595Every   = 200 * time.Millisecond
	l595Age     = 10 * time.Second
	l595Fresh   = time.Second

	l595OpenWait = 200 * time.Millisecond
	l595OpenGap  = time.Second
	l595MaxLive  = 5
	l595PerSec   = 200
)

var l595Stat struct {
	reg    atomic.Uint64 // conns watched
	now    atomic.Int64
	kept   atomic.Int64 // bytes kept for them
	capped atomic.Uint64
	dark   atomic.Uint64 // visits that found a dark sub
	noTgt  atomic.Uint64
	res    atomic.Uint64 // resends that queued chunks
	chunks atomic.Uint64
	bytes  atomic.Uint64
	prim   atomic.Uint64 // primaries moved
	opens  atomic.Uint64
	refuse atomic.Uint64 // opens over l595PerSec
	sec    atomic.Int64
	secN   atomic.Int64
	logAt  atomic.Int64
}

var (
	l595Conns sync.Map // *mConn -> struct{}
	l595Once  sync.Once
	l595Hold  atomic.Bool // tests drive the visits themselves
	// l595DarkHook: tests replace the link evidence.
	l595DarkHook atomic.Pointer[func(*msub) (dark, live bool)]
)

func init() {
	l595On.Store(envBoolDefault("HS2_L595_UPKEEP", true))
	b := int64(envIntDefault("HS2_L595_BUDGET_MB", 0)) << 20
	if b <= 0 {
		b = min(max(rescueMemTotal()/20, 32<<20), 512<<20)
	}
	l595Max.Store(b)
}

func l595LogPart() string {
	s := &l595Stat
	return fmt.Sprintf("l595 upkeep %v watched %d (now %d) kept %d KB of %d MB capped %d dark %d notgt %d resends %d chunks %d (%d KB) prim %d opens %d refused %d",
		l595On.Load(), s.reg.Load(), s.now.Load(), s.kept.Load()>>10, l595Max.Load()>>20, s.capped.Load(), s.dark.Load(), s.noTgt.Load(),
		s.res.Load(), s.chunks.Load(), s.bytes.Load()>>10, s.prim.Load(), s.opens.Load(), s.refuse.Load())
}

// l595UpLocked: m is an upload this key keeps.
func (m *mConn) l595UpLocked() bool {
	return l595On.Load() && m.iran && m.lite && m.stN == 0 && m.mode == planeLight && m.sendOff > l595From && m.callLikeAt.IsZero() ||
		m.l604DownLocked() // l604: a large download at the exit
}

// l595RegLocked (keepSentLocked, m keeps chunks as an upload).
func (m *mConn) l595RegLocked() {
	if m.l595Reg {
		return
	}
	m.l595Reg = true
	l595Conns.Store(m, struct{}{})
	l595Stat.reg.Add(1)
	l595Stat.now.Add(1)
	l595Once.Do(func() { go l595Loop() })
}

func l595Loop() {
	t := time.NewTicker(l595Every)
	defer t.Stop()
	for range t.C {
		if l595Hold.Load() {
			continue
		}
		now, nowc := time.Now(), ctrlNow()
		l595Conns.Range(func(k, _ any) bool {
			m := k.(*mConn)
			m.mu.Lock()
			if !m.l595VisitLocked(now, nowc) {
				m.l595Reg = false
				l595Conns.Delete(m)
				l595Stat.now.Add(-1)
			}
			m.mu.Unlock()
			return true
		})
		n := monoNano(now)
		if last := l595Stat.logAt.Load(); n-last >= int64(time.Minute) && l595Stat.reg.Load() > 0 {
			l595Stat.logAt.Store(n)
			log.Printf("mconn %s", l595LogPart())
		}
	}
}

// l595Link: s's link is dark, or is known to live (neither: not known).
func l595Link(s *msub, nowc int64) (dark, live bool) {
	if h := l595DarkHook.Load(); h != nil {
		return (*h)(s)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false, false
	}
	if l676Marked(s, mtr) { // ACK روی دادهٔ ایران هم تازه می‌ماند؛ سند، bytes_acked است
		return true, false
	}
	if !cs226Silent(s, nowc) {
		return false, time.Duration(nowc-mtr.lastRd.Load()) < l595Fresh
	}
	var tc *net.TCPConn
	if tc = subTCP(s); tc == nil {
		return false, false
	}
	unacked, lastAck, ok := tcpAckAge(tc)
	if !ok {
		return false, false
	}
	quiet := lastAck >= darkcallAfter()
	return quiet && unacked > 0, !quiet
}

// l595VisitLocked (under m.mu): false: stop watching m.
func (m *mConn) l595VisitLocked(now time.Time, nowc int64) bool {
	if m.ended || m.closing || !l595On.Load() || m.keptBytes == 0 && !m.l88HeldLocked() {
		return false
	}
	if m.stN == 0 && m.mode != planeLight { // moved to a bulk sub: nothing would resend them
		for _, s := range m.subs {
			m.dropSentLocked(s, len(s.sent))
		}
		return false
	}
	if m.handshaking || !m.l595UpLocked() && !((m.iran || dlKeepOn()) && m.stN > 0) {
		return true
	}
	live := 0
	var dark []*msub
	var to *msub
	p := m.primary.Load()
	for _, s := range m.subs {
		if s.dead || s.retired || s.bulk.Load() {
			continue
		}
		live++
		d, l := l595Link(s, nowc)
		switch {
		case d:
			dark = append(dark, s)
		case !l || s.closeHS || s.closeAfter || s.gated || s.rrAband:
		case to == nil || s == p || to != p && s.qBytes < to.qBytes:
			to = s
		}
	}
	if len(dark) == 0 {
		m.l595NoTgt = time.Time{}
		return true
	}
	l595Stat.dark.Add(1)
	if to == nil {
		l595Stat.noTgt.Add(1)
		if len(dark) == live {
			m.l595OpenLocked(dark, live, now)
		}
		return true
	}
	m.l595NoTgt = time.Time{}
	for _, s := range dark {
		n, b := m.l595ResendLocked(s, to, now)
		if n > 0 {
			l595Stat.res.Add(1)
			l595Stat.chunks.Add(uint64(n))
			l595Stat.bytes.Add(uint64(b))
			m.tr.ev("l595: dark sub %d resends %d chunks (%d B) on sub %d", s.idx, n, b, to.idx)
		}
		if s == p {
			m.prefPrimary = to
			m.setPrimaryLocked()
			m.pStuckSince, m.qHighSince = time.Time{}, time.Time{}
			l595Stat.prim.Add(1)
			m.tr.ev("l595: primary %d -> %d: link dark", s.idx, to.idx)
		}
	}
	m.sendCond.Broadcast()
	return true
}

// l595OpenLocked: every live sub is dark.
func (m *mConn) l595OpenLocked(dark []*msub, live int, now time.Time) {
	if m.l595NoTgt.IsZero() {
		m.l595NoTgt = now
		m.kickMgr() // b449's dark open looks now
		return
	}
	if now.Sub(m.l595NoTgt) < l595OpenWait || now.Sub(m.l595OpenAt) < l595OpenGap || live >= l595MaxLive ||
		m.lightOpen2 || m.open == nil || m.stN > 0 || m.wantBulk || m.peerFin {
		return
	}
	if sec := now.Unix(); l595Stat.sec.Swap(sec) != sec {
		l595Stat.secN.Store(0)
	}
	if l595Stat.secN.Add(1) > l595PerSec {
		l595Stat.refuse.Add(1)
		return
	}
	m.l595OpenAt = now
	m.lightOpen2 = true
	l595Stat.opens.Add(1)
	m.tr.ev("l595: every sub's link dark: open a further sub")
	avoid := make([]any, 0, len(dark)+len(m.deadKeys)+2)
	for _, s := range dark {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	avoid = m.l595FirstMarkLocked(avoid)
	go m.openLight2(l480WithLiveAlways(avoid))
}

// l595FirstMarkLocked: the exit may not know m yet (it consumed nothing on
// any sub): the open goes as first-or-join (l499). A plain join would be
// reset by the exit 5 s later, and the conn with it.
func (m *mConn) l595FirstMarkLocked(avoid []any) []any {
	if !l595On.Load() {
		return avoid
	}
	for _, s := range m.subs {
		if _, c, ok := darkcallMarks(s); ok && c > 0 {
			return avoid
		}
	}
	return m.l499FirstRescueLocked(avoid)
}

// l595ResendLocked: s's kept, queued and in-write chunks not yet given away
// and not held by to go to the front of to's queue. cs223's "delivered"
// claims are not trusted here: they come from written marks of a sub that
// joined with a hole (b262), and a wrong skip is a hole for good.
func (m *mConn) l595ResendLocked(s, to *msub, now time.Time) (n, bytes int) {
	all := subSeqChunks(s)
	end := s.l595End
	k := 0
	for _, c := range all {
		if e := c.off + uint64(c.n); e > s.l595End || c.kind != mRecData {
			end = max(end, e)
			all[k] = c
			k++
		}
	}
	cs := fx212SkipHeld(all[:k], to)
	if cut := m.l607CutLocked(s, to, cs, now); len(cut) < len(cs) { // l607: a piece now, the rest at later visits
		if cs = cut; len(cs) == 0 {
			return 0, 0
		}
		l := cs[len(cs)-1]
		end = max(s.l595End, l.off+uint64(l.n))
	}
	s.l595End = end
	if len(cs) == 0 {
		return 0, 0
	}
	s.gaveTo, s.gaveEnd = to, max(s.gaveEnd, end) // a later death resend skips these
	pushFrontLocked(to, cs)
	for _, c := range cs {
		bytes += c.n
	}
	obs.mconnDupBytes.Add(uint64(bytes))
	return len(cs), bytes
}
