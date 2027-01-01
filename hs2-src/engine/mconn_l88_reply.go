package engine

import (
	"fmt"
	"sync/atomic"
)

// HS2_L88_REPLYDARK (default on, =0 off; each side alone, no wire change): a
// short answer of a striped connection that waits behind a dark link.
//
// Lab st88b f1b, an upload started 90 ms before its path was cut: every byte
// was at the exit 1.37 s after the start, over the sub Iran had opened beside.
// The exit's one-byte answer was queued on the first sub, whose link was dark
// with its socket full, so it was never written. Nobody looked: l596 leaves a
// connection with a stripe sub to l595, and l595 watches a connection from its
// first chunk kept, which is the first one written. The answer came when the
// path did (9.2 s; a path that stays down: when TCP gives the link up, 20-30 s).
//
// With the key a striped connection is watched from the send on, and for as
// long as a sub of it has an unwritten chunk; l595's visit moves that chunk, as
// it moves kept ones, to a live sub. The receiver drops a second copy by offset.
//
// The same file sizes the ring a sub's sudden death arms (HS2_L88_UPRING, both
// sides): l597ArmLocked copies the unread bytes of the dead sub into a records
// ring, but that ring stopped at rrRingCap (32 KB) and kept the newest bytes
// only. A 2.6 MB upload 0.3 s old was reset for the 226 KB before them, which
// the dead sub's chunks still held (st88b f1b, 0.4 s). Now the ring is made for
// the whole tail, from l543's budget (RAM/10, at most 2 GB, for the process);
// refused: as before. It lives for the rescue round; the dead sub's chunks are
// freed right after the copy, and what the peer asks for is queued once more
// (as by every rescue), so a mass death costs at most twice that budget.
var l88Reply atomic.Bool

var l88ReplyStat struct {
	reg   atomic.Uint64 // connections watched from a send
	held  atomic.Uint64 // visits kept only by an unwritten chunk
	whole atomic.Uint64 // rings armed for the whole tail
	no    atomic.Uint64 // ... refused by the budget
}

func init() { l88Reply.Store(envBoolDefault("HS2_L88_REPLYDARK", true)) }

func l88ReplyLogPart() string {
	s := &l88ReplyStat
	return fmt.Sprintf(" replydark %v reg %d held %d · armed whole %d refused %d", l88Reply.Load(), s.reg.Load(), s.held.Load(), s.whole.Load(), s.no.Load())
}

// l88RegLocked (under m.mu, a chunk was queued). Only with STRIPE_RESEND on: a
// stripe that keeps no chunks is none of l595's.
func (m *mConn) l88RegLocked() {
	if m.stN > 0 && !m.l595Reg && m.lite && l88Reply.Load() && l595On.Load() && stripeResend.Load() && (m.iran || dlKeepOn()) {
		l88ReplyStat.reg.Add(1)
		m.l595RegLocked()
	}
}

// l88HeldLocked (l595's visit, nothing kept): a sub has a chunk not written.
func (m *mConn) l88HeldLocked() bool {
	if m.stN == 0 || !l88Reply.Load() {
		return false
	}
	for _, s := range m.subs {
		if !s.dead && !s.retired && l683AnyFrom(s, 0) {
			l88ReplyStat.held.Add(1)
			return true
		}
	}
	return false
}

// l88ArmWhole (l597ArmLocked, an empty ring, under rkMu): room for n bytes and
// for what the connection writes while the rescue asks.
func (r *rescueRing) l88ArmWhole(n int) {
	if !l88Ring.Load() || !l543On.Load() || r.buf != nil {
		return
	}
	r.l88Arm = true
	if n <= rrRingCap {
		return
	}
	c := l543CapB() // 16 MB, 6 MB while the budget is half used
	if n > c {
		l88ReplyStat.no.Add(1) // it would not cover: no memory for it
		return
	}
	want := min((n+max(n/2, 256<<10)+64<<10-1)&^(64<<10-1), c)
	r.kWant = want
	if !r.memTake(rrRingCap) {
		return
	}
	if !r.l543Grow(want - rrRingCap) {
		rrStat.mem.Add(-int64(rrRingCap))
		l88ReplyStat.no.Add(1)
		return
	}
	r.buf, r.head, r.n = rpGet(want), 0, 0
	l88ReplyStat.whole.Add(1)
}

// l88Follow (rrKeepLocked, a rescue round waits for its answer): n more bytes
// must not push out the oldest ones of an armed ring, which the answer may ask
// for (st88b f2b: armed at 296955, sent 722939 when ACK(0,0) came).
func (r *rescueRing) l88Follow(n int) {
	if need := r.n + n; r.l88Arm && need > len(r.buf) && l88Ring.Load() {
		r.kWant = max(r.kWant, min(2*need, l543CapB()))
	}
}
