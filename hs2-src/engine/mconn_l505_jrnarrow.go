package engine

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// l505 HS2_L505_JRNARROW (default off, lab A/B; Kharej acts, no wire change):
// rc15f's join resend, narrowed.
//
// Lab l505 (lab1 netns, rc15p5, THR=16kb/s + blackholes, 8 ABBA pairs):
// JOINRES off made the worst call stall 3.8 s longer (callmax 6.7 -> 10.5 s,
// 7 of 8 pairs), but JOINRES on had more 2 s stalls (st2 9.9 vs 5.5 *): each
// res pushed the silent sub's whole kept history (~117 chunks in the lab, ~35
// in production) in front of the fresh sub's call data, most of it sent while
// the link still worked and already read by Iran.
//
// Now (key on) a silent sub gives the joining sub only
//   - chunks it never sent (still queued on it), and
//   - sent chunks written after its link went quiet: write time >=
//     lastRecv - one RTT (subSrtt, else l505RttDef) — copies written before
//     that went out while the link still answered;
//   - none the peer acked (l495 c.acked),
//
// lowest offsets first, at most l505Cap chunks per silent sub and join
// (b270End/gaveEnd then mark only what was given, so a later join or death
// resend takes the rest).
var l505Narrow atomic.Bool

func init() { l505Narrow.Store(envBoolDefault("HS2_L505_JRNARROW", false)) }

var l505Cap = envIntDefault("HS2_L505_JRCAP", 64)

const l505RttDef = 150 * time.Millisecond

var l505Stat struct {
	res    atomic.Uint64 // narrowed resends that queued something
	chunks atomic.Uint64 // chunks queued
	old    atomic.Uint64 // sent chunks left out: written before the silence
	acked  atomic.Uint64 // ... acked by the peer
	capped atomic.Uint64 // ... over the cap
}

func l505LogPart() string {
	return fmt.Sprintf(" · l505 jrnarrow on %v res %d chunks %d old %d acked %d capped %d", l505Narrow.Load(),
		l505Stat.res.Load(), l505Stat.chunks.Load(), l505Stat.old.Load(), l505Stat.acked.Load(), l505Stat.capped.Load())
}

// l505StrandedChunks: s's sequenced chunks that may be stranded on its dead
// link (offset order).
func l505StrandedChunks(s *msub) []*mchunk {
	rtt := s.subSrtt
	if rtt <= 0 {
		rtt = l505RttDef
	}
	cut := monoTime(s.lastRecv.Load()).Add(-rtt)
	var cs []*mchunk
	for _, r := range s.sent {
		switch {
		case r.c.acked:
			l505Stat.acked.Add(1)
		case r.t.Before(cut):
			l505Stat.old.Add(1)
		default:
			cs = append(cs, r.c)
		}
	}
	for _, c := range s.q {
		if c.seq() {
			cs = append(cs, c)
		}
	}
	if s.cur != nil && s.cur.seq() {
		cs = append(cs, s.cur)
	}
	for _, c := range s.curMore {
		if c.seq() {
			cs = append(cs, c)
		}
	}
	slices.SortFunc(cs, func(a, b *mchunk) int {
		switch {
		case a.off < b.off:
			return -1
		case a.off > b.off:
			return 1
		}
		return 0
	})
	return slices.CompactFunc(cs, func(a, b *mchunk) bool { return a == b })
}

// l505ResendLocked (under m.mu): the narrowed b270ResendLocked for rc15f.
func (m *mConn) l505ResendLocked(s, b *msub, now time.Time) int {
	if !m.callKeepLocked() || !cs223CallResend.Load() || !stripeResend.Load() || m.stN != 0 || m.ended {
		return 0
	}
	cs := l505StrandedChunks(s)
	cs = fx212SkipHeld(cs, b)
	cs = m.cs223SkipDelivered(cs, b)
	if s.b270End > 0 {
		k := 0
		for _, c := range cs {
			if c.off+uint64(c.n) > s.b270End {
				cs[k] = c
				k++
			}
		}
		cs = cs[:k]
	}
	if len(cs) == 0 {
		return 0
	}
	if l505Cap > 0 && len(cs) > l505Cap {
		l505Stat.capped.Add(uint64(len(cs) - l505Cap))
		cs = cs[:l505Cap]
	}
	end := uint64(0)
	nb := 0
	for _, c := range cs {
		end = max(end, c.off+uint64(c.n))
		nb += c.n
	}
	s.b270End = max(s.b270End, end)
	s.gaveTo, s.gaveEnd = b, max(s.gaveEnd, end)
	pushFrontLocked(b, cs)
	obs.mconnDupBytes.Add(uint64(nb))
	l505Stat.res.Add(1)
	l505Stat.chunks.Add(uint64(len(cs)))
	m.tr.ev("l505: silent sub %d resends %d chunks (%d B) on joining sub %d", s.idx, len(cs), nb, b.idx)
	if m.sendCond.L != nil {
		m.sendCond.Broadcast()
	}
	return len(cs)
}
