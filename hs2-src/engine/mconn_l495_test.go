package engine

import (
	"testing"
	"time"
)

func l495Keys(t *testing.T, ack, loop bool) {
	t.Helper()
	o1, o2, o3 := l495AckSkip.Load(), l495B274Loop.Load(), keepStallOn.Load()
	t.Cleanup(func() { l495AckSkip.Store(o1); l495B274Loop.Store(o2); keepStallOn.Store(o3) })
	l495AckSkip.Store(ack)
	l495B274Loop.Store(loop)
	keepStallOn.Store(true)
}

// l495 ACKSKIP: the give-up resend leaves out what the peer read on another
// sub (proven by that sub's ack trim) and what the given-up sub's own acks
// proved since it last wrote; off: the cs223 range.
func TestL495AckSkip(t *testing.T) {
	for _, on := range []bool{false, true} {
		cs223Keys(t)
		l495Keys(t, on, false)
		old := subAckMarks
		t.Cleanup(func() { subAckMarks = old })
		subAckMarks = func(x *msub) (uint32, uint32, bool) {
			if x.idx == 2 { // the fresh target: nothing acked yet
				return 0, 0, true
			}
			return 10, 10, true // s and o: the peer consumed up to mark 10
		}
		m := &mConn{lite: true, callLikeAt: time.Now()}
		s := &msub{m: m, idx: 0}
		o := &msub{m: m, idx: 1, missEnd: 1 << 40}
		b := &msub{m: m, idx: 2, missEnd: 1 << 40}
		now := time.Now()
		c0, c1, c2, c3 := cs223Chunk(0, 100), cs223Chunk(100, 100), cs223Chunk(200, 100), cs223Chunk(300, 100)
		for _, c := range []*mchunk{c0, c1, c2} {
			c.refs.Add(1) // a second copy on o
		}
		// s: c0 acked (w 5), c1 c2 c3 not (w 20); o: c1 c2 acked (w 8), c3 not
		s.sent = []sentRec{{c: c0, t: now, w: 5, marked: true}, {c: c1, t: now, w: 20, marked: true},
			{c: c2, t: now, w: 20, marked: true}, {c: c3, t: now, w: 20, marked: true}}
		o.sent = []sentRec{{c: c0, t: now, w: 8, marked: true}, {c: c1, t: now, w: 8, marked: true}, {c: c2, t: now, w: 8, marked: true}}
		m.keptBytes = 700
		keepStallStat.kept.Add(700)
		m.subs = []*msub{s, o, b}
		n := m.cs223GiveUpResendLocked(s, b)
		if !on {
			if n != 4 || b.q[0] != c0 {
				t.Fatalf("off: queued %d, want 4 from 0", n)
			}
		} else {
			if n != 1 || b.q[0] != c3 || s.gaveEnd != 400 {
				t.Fatalf("on: queued %d (want only c3), gaveEnd %d", n, s.gaveEnd)
			}
		}
		for len(s.sent) > 0 {
			m.dropSentLocked(s, 1)
		}
		for len(o.sent) > 0 {
			m.dropSentLocked(o, 1)
		}
	}
	if c := getChunk(mRecData); c.acked {
		t.Fatal("a pooled chunk kept its acked mark")
	}
}

// l495 B274LOOP: in the open backoff the manager asks neither b274 nor the
// call budget.
func TestL495B274Loop(t *testing.T) {
	l495Keys(t, false, true)
	now := time.Now()
	m := &mConn{lite: true}
	m.lightRetryAt = now.Add(time.Second)
	c0 := l495Stat.loopCut.Load()
	if !m.l495InBackoff(now) || l495Stat.loopCut.Load() != c0+1 {
		t.Fatal("in backoff: want true")
	}
	if m.l495InBackoff(now.Add(2 * time.Second)) {
		t.Fatal("after backoff: want false")
	}
	l495B274Loop.Store(false)
	if m.l495InBackoff(now) {
		t.Fatal("key off: want false")
	}
}
