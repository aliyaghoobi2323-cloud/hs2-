package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l495 (lab3, targeted class-b call stall; l490 VERDICT §3):
//
// HS2_L495_ACKSKIP (default on since rc15p5, =0 off): the cs223 give-up resend re-sent a range
// far larger than what was lost (l490 d1C: the receiver held up to offset
// 60960, the resend began at 10880; median 80 KB, max 249 KB per give-up =
// 10..30 s of an 8 KB/s call), so the truly missing bytes queued behind
// duplicates on the fresh link. With the key on:
//   - before the give-up resend collects the given-up sub's chunks, every
//     sub's acked prefix is trimmed (keepStallTrimSubLocked; a sub that no
//     longer writes never trimmed what its peer had already consumed);
//   - a chunk released with ack proof on ANY sub is marked (mchunk.acked)
//     and left out of the give-up resend: the peer's reader took it (the
//     latest ack known for the connection, per chunk).
//
// HS2_L495_B274LOOP (default on since rc15p4, =0 off): a one-sub call in its open backoff
// (lightRetryAt) asked b274 for its second sub and passed the call budget on
// every manager wake (~20 ms: "b274: one-sub call, reopen its second sub" +
// "call: upgrade to dual" repeated, callStat.upgrades and b274 asked counted
// each time) without opening. With the key on the backoff is checked first:
// no b274 ask and no budget pass until it ends.
var (
	l495AckSkip  atomic.Bool
	l495B274Loop atomic.Bool
)

func init() {
	// rc15p5: ACKSKIP default on (lab3 l495/l496/l499, =0 off).
	l495AckSkip.Store(envBoolDefault("HS2_L495_ACKSKIP", true))
	// rc15p4: B274LOOP default on (lab3 l495: b274 loop 5050 -> 34 *, no
	// light/call metric worse). ACKSKIP stays off (still under test on lab3):
	// to ship it, flip the "false" above to true and add it to TestRC15p1Defaults.
	l495B274Loop.Store(envBoolDefault("HS2_L495_B274LOOP", true))
}

var l495Stat struct {
	skipC   atomic.Uint64 // give-up resend chunks left out: acked on some sub
	skipB   atomic.Uint64
	trimmed atomic.Uint64 // give-up refresh trims that released chunks
	loopCut atomic.Uint64 // manager wakes in the open backoff not asking b274 / the budget
}

func l495LogPart() string {
	s := &l495Stat
	return fmt.Sprintf(" · l495 ackskip %v %d (%d KB) trim %d b274loop %v cut %d", l495AckSkip.Load(), s.skipC.Load(), s.skipB.Load()>>10,
		s.trimmed.Load(), l495B274Loop.Load(), s.loopCut.Load())
}

// l495RefreshTrimLocked (under m.mu, key on): trim every sub's acked prefix
// now (marks proven chunks via keepStallTrimSubLocked).
func (m *mConn) l495RefreshTrimLocked(s *msub) {
	if !l495AckSkip.Load() || !keepStallOn.Load() {
		return
	}
	now := time.Now()
	n0 := len(s.sent)
	for _, x := range m.subs {
		if x != s {
			m.keepStallTrimSubLocked(x, nil, now)
		}
	}
	m.keepStallTrimSubLocked(s, nil, now)
	if len(s.sent) < n0 {
		l495Stat.trimmed.Add(1)
	}
}

// l495SkipAcked (under m.mu, key on): cs without the DATA chunks the peer
// read on some sub.
func l495SkipAcked(cs []*mchunk) []*mchunk {
	if !l495AckSkip.Load() {
		return cs
	}
	out := cs[:0]
	for _, c := range cs {
		if c.kind == mRecData && c.acked {
			l495Stat.skipC.Add(1)
			l495Stat.skipB.Add(uint64(c.n))
			continue
		}
		out = append(out, c)
	}
	return out
}

// l495InBackoff (under m.mu): key on and the conn waits out an open backoff.
func (m *mConn) l495InBackoff(now time.Time) bool {
	if !l495B274Loop.Load() || !now.Before(m.lightRetryAt) {
		return false
	}
	l495Stat.loopCut.Add(1)
	return true
}
