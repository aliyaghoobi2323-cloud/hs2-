package engine

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// ---- l543 HS2_L543_HEAVYKEEP (default on since rc15p12; the sending side) --------------
//
// l540 r1B/r5B (lab2, 30 s cut of one Iran IP): a heavy lite conn's primary
// rode the cut path. darkcall moved the primary but "unconsumed 4194304
// resent 0 covered false": the records ring held 32 KB [sendOff-32K,
// sendOff) while the peer lacked [consumed, qStart) = 4.2 MB. Those bytes
// were written into the dead socket only; no copy existed anywhere (the
// kernel's send buffer is not readable back, smux keeps nothing after
// mConn.Write). ~30 s later the reader's gap timer ended the conn ("missing
// bytes never arrived") and the user's heavy download was reset for a cut
// that a live second sub could have carried.
//
// A receiver-driven resend (RRST/rescue asking for the gap) cannot help on
// its own: the sender holds nothing to resend. So the copy must be kept.
//
// With the key on, a lite (not call) records conn's ring is sized, on the
// write path (rrKeepLocked, at most every l543Every per conn), to cover its
// in-flight bytes: the largest written-not-consumed span of a live sub (ack
// marks: counters, no syscall) plus every live sub's queue and chunks being
// written, x5/4, rounded to 64 KB, at most HS2_L543_KEEP_MB (default 6: the
// 4 MB consume window plus queues). The target goes up at once and down
// after rrRateSecs seconds at most half of it (the sweeper's shrinkIdle then
// gives the bytes back). Growth past rrRingCap for such a ring is charged to
// its own global budget l543Max (HS2_L543_BUDGET_MB; unset: RAM/10, at least
// 64 MB, at most 2048 MB) and not to rrBigMax, so heavy downloads never take
// the calls' big budget; when l543Max is spent the ring falls back to the
// old rules (no worse than today). darkcall's switch (dcSwitchLocked) then
// resends [from, hi) from the ring (pushResendLocked); the reader's
// reassembly drops offsets it already has: no missing byte, no duplicate
// delivered.
//
// Cost at 4x users: per covered heavy conn ~(in-flight x 5/4) <= 6 MB, the
// total bounded by l543Max; one extra memcpy of the heavy's bytes into the
// ring (~0.1 % of a core per 10 MB/s). The wire is unchanged (the resend is
// cs189's own DATA at old offsets), so old peers need nothing.
//
// Counters on the rescue-rec line: "l543 on B want N up N no N down N mem
// KB of MB".

const l543Every = 50 * time.Millisecond

var (
	l543On     atomic.Bool
	l543KeepB  = 6 << 20
	l543Max    atomic.Int64
	l543MaxSrc string
	l543Stat   struct {
		mem  atomic.Int64  // bytes of rings above rrRingCap charged to l543Max
		want atomic.Uint64 // rings given a keep target
		up   atomic.Uint64 // growths charged to l543Max
		no   atomic.Uint64 // growths refused (budget spent)
		down atomic.Uint64 // targets lowered
	}
)

func init() {
	l543On.Store(envBoolDefault("HS2_L543_HEAVYKEEP", true))
	l543KeepB = max(envIntDefault("HS2_L543_KEEP_MB", 6), 1) << 20
	b, src := l543BudgetFrom(os.Getenv("HS2_L543_BUDGET_MB"), rescueMemTotal)
	l543Max.Store(b)
	l543MaxSrc = src
}

// l543BudgetFrom: the global keep budget: v MB when set (> 0), else RAM/10
// in [64 MB, 2 GB].
func l543BudgetFrom(v string, ram func() int64) (int64, string) {
	if v != "" {
		var mb int64
		if _, err := fmt.Sscan(v, &mb); err == nil && mb > 0 {
			return mb << 20, "env"
		}
	}
	b := ram() / 10
	return min(max(b, 64<<20), 2048<<20), "ram/10"
}

func l543LogPart() string {
	s := &l543Stat
	return fmt.Sprintf(" · l543 on %v want %d up %d no %d down %d mem %d KB of %d MB",
		l543On.Load(), s.want.Load(), s.up.Load(), s.no.Load(), s.down.Load(), s.mem.Load()>>10, l543Max.Load()>>20)
}

// l543Take: n more bytes from l543Max.
func l543Take(n int) bool {
	if l543Stat.mem.Add(int64(n)) > l543Max.Load() {
		l543Stat.mem.Add(-int64(n))
		l543Stat.no.Add(1)
		return false
	}
	l543Stat.up.Add(1)
	return true
}

// l543NeedLocked (under m.mu): the in-flight bytes the ring must span.
func (m *mConn) l543NeedLocked() int {
	unc, q := 0, 0
	for _, s := range m.subs {
		if s.dead || s.retired || s.bulk.Load() {
			continue
		}
		if w, c, ok := darkcallMarks(s); ok {
			unc = max(unc, int(w-c)) // uint32 wrap
		}
		q += s.qBytes
		if c := s.cur; c != nil {
			q += c.n
		}
		for _, c := range s.curMore {
			q += c.n
		}
	}
	return unc + q
}

// l543KeepLocked (under m.mu and rkMu; rrKeepLocked, before the new bytes
// enter the ring): set the ring's keep target from the conn's in-flight
// need, so the ring already holds the bytes when the primary's path is cut.
func (m *mConn) l543KeepLocked() {
	r := &m.rk
	if !l543On.Load() || !m.rscCap || !r.on || !r.rec || r.call || m.heavy || m.wantBulk {
		return
	}
	t := monoNano(time.Now())
	if t-r.kAt < int64(l543Every) {
		return
	}
	r.kAt = t
	need := m.l543NeedLocked()
	w := r.l614WantFor(need, l543WantFor(need))
	switch {
	case w > r.kWant:
		if r.kWant == 0 {
			l543Stat.want.Add(1)
		}
		r.kWant, r.kLowT0 = w, 0
	case r.kWant > 0 && w <= r.kWant/2:
		if r.kLowT0 == 0 {
			r.kLowT0 = t
		} else if t-r.kLowT0 >= int64(max(rrRateSecs, 1))*int64(time.Second) {
			r.kWant, r.kLowT0 = w, 0 // the sweeper's shrinkIdle gives the bytes back
			l543Stat.down.Add(1)
		}
	default:
		r.kLowT0 = 0
	}
}

// l543WantFor: the keep target for an in-flight need (0: none): need x5/4,
// rounded to 64 KB, at most l543CapB() (l553 KEEPADAPT; else the 6 MB cap).
func l543WantFor(need int) int {
	if need <= rrRingCap {
		return 0
	}
	w := (need*5/4 + 64<<10 - 1) &^ (64<<10 - 1)
	if c := l543CapB(); w > c {
		w = c
	}
	if w > l543KeepB {
		l553Stat.big.Add(1)
	}
	return w
}

// l543Grow (rescueRing.add, a records ring past rrRingCap): charge the
// growth to l543Max when the ring has a keep target; false: the old rules
// (bigTake) decide.
func (r *rescueRing) l543Grow(n int) bool {
	if r.kWant == 0 || n <= 0 || !l543On.Load() || !l543Take(n) {
		return false
	}
	r.kB += n
	return true
}

// l543Gone: gone bytes leave the ring, those charged to l543Max first;
// returns the rest (from big).
func (r *rescueRing) l543Gone(gone int) int {
	k := min(r.kB, gone)
	if k > 0 {
		r.kB -= k
		l543Stat.mem.Add(-int64(k))
	}
	return gone - k
}
