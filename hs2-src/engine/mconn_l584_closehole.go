package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l584 HS2_L584_CLOSEHOLE (default on, =0 off; each side alone, no wire
// change): a sub given up in the close handshake (CLOSE-REQ) leaves no byte
// behind that rides on one copy only.
//
// Lab3 l583 HQ-Q-b (healthy net, call 23, silent 7.7 s): the call's sub 0
// had carried nothing for 3 s (Kharej's side of its link sat in a TCP loss
// recovery) while sub 2 carried it. lite's rescue (every sub on a lowered
// path) gave the copy sub 2 up and asked for a new one; until sub 3 joined
// 23 ms later the call was single on the mute sub 0, and [397280,397440)
// went there alone. 3 ms after the join the rescue gave sub 3 up too, and
// [397600,398240) went on sub 0 alone until sub 4 joined. A joining sub is
// given bytes from sendOff on, so Kharej held every later byte behind that
// hole until sub 0's link recovered. The join resends that exist
// need a silent sub and a call on Kharej (rc15f) or are off (l476, l574).
//
// Now:
//   - at the give-up (Iran: closeReqLocked, Kharej: onCloseReq) the chunks
//     only the given-up sub ever got, unproven, go on a live sub at once;
//   - the first sub joining within l584Win of a give-up is given, before
//     anything else, the chunks past the give-up's first unproven byte that
//     rode on one sub only, or whose every holder is silent.
//
// The receiver drops what it has by offset, as for any second copy. Nothing
// is taken off any sub: the handshake, its end offset and a death's own
// resend are as before.
var l584On atomic.Bool

func init() { l584On.Store(envBoolDefault("HS2_L584_CLOSEHOLE", true)) }

const (
	l584Win    = 5 * time.Second
	l584Bytes  = 64 << 10 // one resend's bound
	l584Silent = 400 * time.Millisecond
)

var l584Stat struct {
	arms   atomic.Uint64 // give-ups watched
	gave   atomic.Uint64 // give-ups that put chunks on a live sub
	joins  atomic.Uint64 // joins that took chunks
	chunks atomic.Uint64
	bytes  atomic.Uint64
	capped atomic.Uint64 // resends cut at l584Bytes
	logAt  atomic.Int64
}

func l584LogPart() string {
	s := &l584Stat
	return fmt.Sprintf(" · l584 closehole %v arms %d gave %d joins %d chunks %d (%d KB) capped %d", l584On.Load(),
		s.arms.Load(), s.gave.Load(), s.joins.Load(), s.chunks.Load(), s.bytes.Load()>>10, s.capped.Load())
}

// l584Log: one line per 10 s at most (Kharej prints no capstat line).
func l584Log() {
	now := monoNano(time.Now())
	last := l584Stat.logAt.Load()
	if last != 0 && now-last < int64(10*time.Second) || !l584Stat.logAt.CompareAndSwap(last, now) {
		return
	}
	log.Printf("mconn%s", l584LogPart())
}

// l584OKLocked: m is a light, kept, unstriped lite connection past its raw
// handshake that sends two copies.
func (m *mConn) l584OKLocked() bool {
	return l584On.Load() && m.lite && m.mode == planeLight && m.stN == 0 && !m.ended && !m.handshaking && !m.dupOff && m.anyKeepLocked()
}

// l584ArmLocked (under m.mu): s was just given up (s.retired is set).
func (m *mConn) l584ArmLocked(s *msub, now time.Time) {
	if s.stripe || s.bulk.Load() || !m.l584OKLocked() {
		return
	}
	l584Stat.arms.Add(1)
	l584Log()
	m.l495RefreshTrimLocked(s)
	lo := m.sendOff
	var only []*mchunk
	for _, c := range subSeqChunks(s) {
		if c.acked {
			continue
		}
		lo = min(lo, c.off)
		if c.copies <= 1 {
			only = append(only, c)
		}
	}
	if m.l584At.IsZero() || now.Sub(m.l584At) > l584Win || lo < m.l584Lo {
		m.l584Lo = lo
	}
	m.l584At = now
	var b *msub
	for _, x := range m.subs {
		if x == s || x.dead || x.retired || x.closeHS || x.closeAfter || x.gated || x.rrAband || x.bulk.Load() {
			continue
		}
		if b == nil || x.lastRecv.Load() > b.lastRecv.Load() {
			b = x
		}
	}
	if b == nil {
		return // the joining sub takes them (l584JoinLocked)
	}
	if n := m.l584PushLocked(b, only); n > 0 {
		l584Stat.gave.Add(1)
		m.tr.ev("l584: given-up sub %d: %d chunks only it had go on sub %d, from=%d", s.idx, n, b.idx, only[0].off)
	}
}

// l584JoinLocked (addSubLocked, under m.mu, nw just added).
func (m *mConn) l584JoinLocked(nw *msub, now time.Time) {
	if m.l584At.IsZero() || nw.bulk.Load() {
		return
	}
	at, lo := m.l584At, m.l584Lo
	m.l584At, m.l584Lo = time.Time{}, 0
	if now.Sub(at) > l584Win || !m.l584OKLocked() {
		return
	}
	m.l495RefreshTrimLocked(nw)
	alive := make(map[*mchunk]bool) // chunk -> a holder that was heard lately
	for _, s := range m.subs {
		if s == nw || s.dead || s.rrAband {
			continue
		}
		heard := now.Sub(monoTime(s.lastRecv.Load())) < l584Silent
		for _, c := range subSeqChunks(s) {
			if (c.off+uint64(c.n) > lo || c.kind != mRecData) && !c.acked { // a FIN has no length
				alive[c] = alive[c] || heard && c.copies > 1
			}
		}
	}
	cs := make([]*mchunk, 0, len(alive))
	for c, ok := range alive {
		if !ok {
			cs = append(cs, c)
		}
	}
	sortChunks(cs)
	cs = fx212SkipHeld(cs, nw) // another join resend may have put some on nw
	if n := m.l584PushLocked(nw, cs); n > 0 {
		l584Stat.joins.Add(1)
		m.tr.ev("l584: joining sub %d takes %d chunks the give-up left on one copy, from=%d", nw.idx, n, cs[0].off)
	}
}

// l584PushLocked queues cs (offset order) at the front of b, at most
// l584Bytes. Returns the chunks queued.
func (m *mConn) l584PushLocked(b *msub, cs []*mchunk) int {
	nb := 0
	for i, c := range cs {
		if nb += c.n; nb > l584Bytes && i > 0 {
			nb -= c.n
			cs = cs[:i]
			l584Stat.capped.Add(1)
			break
		}
	}
	if len(cs) == 0 {
		return 0
	}
	pushFrontLocked(b, cs)
	l584Stat.chunks.Add(uint64(len(cs)))
	l584Stat.bytes.Add(uint64(nb))
	obs.mconnDupBytes.Add(uint64(nb))
	if m.sendCond.L != nil {
		m.sendCond.Broadcast()
	}
	return len(cs)
}
